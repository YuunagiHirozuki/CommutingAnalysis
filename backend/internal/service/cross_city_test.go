package service

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"backend/internal/config"
	"backend/internal/graph"
)

func TestLoadMergedDedupConnectivityAndIsochrone(t *testing.T) {
	root := t.TempDir()
	cfg := testConfig("")
	cfg.Params.WalkLinkMaxM = 200
	cfg.Data.Root = root

	// alpha 与 beta 有一个同类型同名同坐标的重复站点(本地 ID 都为 1),
	// beta 另有一条从重复站出发的边,因此合并后两城应连通。
	alphaNodes := []graph.Node{
		{ID: 1, Name: "共享站", Lat: 23.000, Lon: 113.000, Type: "bus", City: "alpha"},
		{ID: 2, Name: "Alpha东", Lat: 23.001, Lon: 113.000, Type: "bus", City: "alpha"},
	}
	alphaEdges := []graph.Edge{{From: 1, To: 2, DistanceM: 500, Mode: "bus"}}
	betaNodes := []graph.Node{
		{ID: 1, Name: " 共享站 ", Lat: 23.00000, Lon: 113.00000, Type: "bus", City: "beta"},
		{ID: 2, Name: "Beta东", Lat: 23.002, Lon: 113.000, Type: "bus", City: "beta"},
	}
	betaEdges := []graph.Edge{{From: 1, To: 2, DistanceM: 500, Mode: "bus"}}
	gammaNodes := []graph.Node{
		{ID: 1, Name: "Gamma南", Lat: 22.500, Lon: 113.500, Type: "bus", City: "gamma"},
	}
	c1 := writeCity(t, filepath.Join(root, "alpha"), alphaNodes, alphaEdges)
	c2 := writeCity(t, filepath.Join(root, "beta"), betaNodes, betaEdges)
	c3 := writeCity(t, filepath.Join(root, "gamma"), gammaNodes, nil)

	eng, err := LoadMerged(cfg, []config.CityConfig{c1, c2, c3})
	if err != nil {
		t.Fatalf("合并加载失败: %v", err)
	}
	// 5 个节点中 alpha/beta 的重复站合并为 1 个,应剩 4 个节点。
	if got := eng.Graph.NodeCount(); got != 4 {
		t.Fatalf("去重后应有 4 节点,实际 %d", got)
	}

	conn := eng.CityConnectivity()
	if len(conn["alpha"]) != 1 || conn["alpha"][0] != "beta" {
		t.Fatalf("alpha 应仅与 beta 连通,实际 %v", conn["alpha"])
	}
	if len(conn["beta"]) != 1 || conn["beta"][0] != "alpha" {
		t.Fatalf("beta 应仅与 alpha 连通,实际 %v", conn["beta"])
	}
	if len(conn["gamma"]) != 0 {
		t.Fatalf("gamma 不应与其他城市连通,实际 %v", conn["gamma"])
	}

	// 合并后的线路几何应保留两条城内边,且from/to已重写为全局 ID。
	if eng.Network == nil || len(eng.Network.Features) != 2 {
		t.Fatalf("合并线路应有 2 条,实际 %v", eng.Network)
	}

	// 从 alpha 站点出发,跨城可达 beta 站点,但不可达孤立的 gamma。
	res, err := eng.Isochrone(IsochroneRequest{
		Latitude: 23.001, Longitude: 113.000, MaxTime: 60,
	})
	if err != nil {
		t.Fatalf("合并引擎计算失败: %v", err)
	}
	if res.ReachableStations < 3 {
		t.Fatalf("应可达 alpha/beta 至少 3 个站点,实际 %d", res.ReachableStations)
	}
	if len(res.ReachedCities) < 2 {
		t.Fatalf("应包含至少两个城市的统计,实际 %+v", res.ReachedCities)
	}
	for _, cs := range res.ReachedCities {
		if cs.Code == "gamma" {
			t.Fatalf("孤立城市 gamma 不应出现在可达统计中: %+v", res.ReachedCities)
		}
	}
	if res.ReachedCities[0].Code != "alpha" && res.ReachedCities[0].Code != "beta" {
		t.Fatalf("可达统计城市异常: %+v", res.ReachedCities)
	}
}

func TestLoadMergedExplicitCrossCityEdges(t *testing.T) {
	root := t.TempDir()
	cfg := testConfig("")
	cfg.Data.Root = root

	// 两城站点相距约 7km,无步行接驳;通过显式跨城边文件建立连接。
	alphaNodes := []graph.Node{
		{ID: 1, Name: "Alpha北", Lat: 23.000, Lon: 113.000, Type: "bus", City: "alpha"},
		{ID: 2, Name: "Alpha总站", Lat: 23.000, Lon: 113.010, Type: "bus", City: "alpha"},
	}
	alphaEdges := []graph.Edge{{From: 1, To: 2, DistanceM: 1000, Mode: "bus"}}
	betaNodes := []graph.Node{
		{ID: 1, Name: "Beta总站", Lat: 23.050, Lon: 113.050, Type: "bus", City: "beta"},
		{ID: 2, Name: "Beta南", Lat: 23.050, Lon: 113.060, Type: "bus", City: "beta"},
	}
	betaEdges := []graph.Edge{{From: 1, To: 2, DistanceM: 1000, Mode: "bus"}}
	c1 := writeCity(t, filepath.Join(root, "alpha"), alphaNodes, alphaEdges)
	c2 := writeCity(t, filepath.Join(root, "beta"), betaNodes, betaEdges)

	// 未提供文件时两城不连通。
	engNoLink, err := LoadMerged(cfg, []config.CityConfig{c1, c2})
	if err != nil {
		t.Fatalf("合并加载失败: %v", err)
	}
	if got := engNoLink.CityConnectivity()["alpha"]; len(got) != 0 {
		t.Fatalf("无跨城边时 alpha 不应连通 beta,实际 %v", got)
	}

	links := []map[string]any{
		{"fromCity": "alpha", "fromStop": 1, "toCity": "beta", "toStop": 1, "distanceM": 7000, "mode": "bus"},
	}
	raw, _ := json.Marshal(links)
	if err := os.WriteFile(filepath.Join(root, "cross_city_edges.json"), raw, 0644); err != nil {
		t.Fatal(err)
	}

	eng, err := LoadMerged(cfg, []config.CityConfig{c1, c2})
	if err != nil {
		t.Fatalf("带显式跨城边合并失败: %v", err)
	}
	conn := eng.CityConnectivity()
	if len(conn["alpha"]) != 1 || conn["alpha"][0] != "beta" {
		t.Fatalf("显式跨城边应连通 alpha 与 beta,实际 %v", conn["alpha"])
	}
	res, err := eng.Isochrone(IsochroneRequest{
		Latitude: 23.000, Longitude: 113.010, MaxTime: 60,
	})
	if err != nil {
		t.Fatalf("合并引擎计算失败: %v", err)
	}
	foundBeta := false
	for _, cs := range res.ReachedCities {
		if cs.Code == "beta" && cs.Stations > 0 {
			foundBeta = true
		}
	}
	if !foundBeta {
		t.Fatalf("应跨城到达 beta,实际统计 %+v", res.ReachedCities)
	}
}
