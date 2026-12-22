// Package service 组合图数据加载、可达性计算与附近站点查询。
package service

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"backend/internal/config"
	"backend/internal/geo"
	"backend/internal/graph"
)

// Engine 持有一个城市的已加载公共交通图与空间索引(启动时加载进内存)。
type Engine struct {
	Graph   *graph.Graph
	Index   *geo.StopIndex
	Stops   []geo.StopRef          // 全量站点(用于最近站查找)
	Network *geo.FeatureCollection // 原始线路几何，仅用于地图可视化，不参与图算法
	Cfg     *config.Config
	City    config.CityConfig

	// NodeCity 节点 ID -> 城市 code;合并引擎用于按城市统计可达结果与判断连通性
	NodeCity  map[int64]string
	CityNames map[string]string // city code -> 城市显示名

	IsTest bool  // 是否为 TEST DATA
	LoadMs int64 // 加载耗时
}

// LoadCity 加载单个城市的图数据。数据目录不存在时返回错误,由调用方决定回退策略。
func LoadCity(cfg *config.Config, city config.CityConfig) (*Engine, error) {
	dir := city.DataDir
	if _, err := os.Stat(filepath.Join(dir, "nodes.json")); err != nil {
		return nil, fmt.Errorf("城市 %s 图数据缺失: %s/nodes.json: %w", city.Name, dir, err)
	}
	start := time.Now()

	var nodes []graph.Node
	if err := readJSON(filepath.Join(dir, "nodes.json"), &nodes); err != nil {
		return nil, fmt.Errorf("读取 nodes.json 失败: %w", err)
	}
	var edges []graph.Edge
	if err := readJSON(filepath.Join(dir, "edges.json"), &edges); err != nil {
		return nil, fmt.Errorf("读取 edges.json 失败: %w", err)
	}

	eng, err := buildEngine(cfg, city, nodes, edges)
	if err != nil {
		return nil, err
	}

	networkPath := filepath.Join(dir, "network.geojson")

	var network geo.FeatureCollection

	if err := readJSON(networkPath, &network); err != nil {
		return nil, fmt.Errorf("读取 network.geojson 失败: %w", err)
	}

	eng.Network = &network

	eng.LoadMs = time.Since(start).Milliseconds()
	return eng, nil
}

// buildEngine 由节点/边构建图与空间索引(LoadCity 与 LoadMerged 共用)。
func buildEngine(cfg *config.Config, city config.CityConfig, nodes []graph.Node, edges []graph.Edge) (*Engine, error) {
	if len(nodes) == 0 {
		return nil, fmt.Errorf("节点数据为空: %s", city.DataDir)
	}
	p := graph.SpeedParams{
		WalkingSpeedKmh:    cfg.Params.WalkingSpeedKmh,
		BusSpeedKmh:        cfg.Params.BusSpeedKmh,
		MetroSpeedKmh:      cfg.Params.MetroSpeedKmh,
		TransferPenaltyMin: cfg.Params.TransferPenaltyMin,
		WalkLinkMaxM:       cfg.Params.WalkLinkMaxM,
	}
	g, err := graph.Build(nodes, edges, p)
	if err != nil {
		return nil, fmt.Errorf("构建图失败: %w", err)
	}
	stops := make([]geo.StopRef, 0, len(nodes))
	for i := range nodes {
		stops = append(stops, geo.StopRef{ID: nodes[i].ID, Lat: nodes[i].Lat, Lon: nodes[i].Lon})
	}
	nodeCity := make(map[int64]string, len(nodes))
	for i := range nodes {
		nodeCity[nodes[i].ID] = city.Code
	}
	return &Engine{
		Graph:     g,
		Index:     geo.BuildStopIndex(stops, cfg.Params.MaxWalkingDistanceM, (city.BBox[1]+city.BBox[3])/2),
		Stops:     stops,
		Cfg:       cfg,
		City:      city,
		NodeCity:  nodeCity,
		CityNames: map[string]string{city.Code: city.Name},
		LoadMs:    0,
	}, nil
}

// LoadFallback 将 TEST DATA 目录加载为回退引擎(保留城市范围用于坐标校验)。
func LoadFallback(cfg *config.Config, scope config.CityConfig) (*Engine, error) {
	eng, err := LoadCity(cfg, config.CityConfig{
		Code:    scope.Code,
		Name:    scope.Name + "(TEST DATA)",
		BBox:    scope.BBox,
		DataDir: cfg.Data.Fallback,
	})
	if err != nil {
		return nil, err
	}
	eng.IsTest = true
	return eng, nil
}

// crossCityDedupMaxM 跨城市重复物理站点合并阈值(同类型+同名+距离不超过该值)。
const crossCityDedupMaxM = 30.0

type mergedCityData struct {
	cfg           config.CityConfig
	network       geo.FeatureCollection
	localToGlobal map[int64]int64
}

// LoadMerged 把所有已加载城市的节点/边/线路合并进同一张全局交通网络图。
// 任意城市之间只要存在站点接驳(全局 WalkLinkMaxM 步行边)、显式跨城边
// (data/cross_city_edges.json)或同站合并,就会自然连通;不写死任何城市组合。
//
// 关键设计:
//   - 各城市本地 ID 统一分配到全局 ID 空间,避免冲突;
//   - 跨城同类型同名的重合站点合并为同一节点(通用去重,不针对具体城市);
//   - network.geojson 的 from/to 重写为全局 ID 并合并,跨城线路可正常显示;
//   - Graph/Build 对合并后全部节点生成 WalkLinkMaxM 步行接驳边,包含跨城接驳。
func LoadMerged(cfg *config.Config, cities []config.CityConfig) (*Engine, error) {
	if len(cities) == 0 {
		return nil, fmt.Errorf("合并城市列表为空")
	}
	start := time.Now()

	var rawNodes []graph.Node
	var rawEdges []graph.Edge
	nodeCity := make(map[int64]string)
	cityNames := make(map[string]string, len(cities))
	datas := make([]mergedCityData, 0, len(cities))
	nextID := int64(0)

	for _, ct := range cities {
		var cn []graph.Node
		var ce []graph.Edge
		var network geo.FeatureCollection
		if err := readJSON(filepath.Join(ct.DataDir, "nodes.json"), &cn); err != nil {
			return nil, fmt.Errorf("城市 %s 读取 nodes.json 失败: %w", ct.Code, err)
		}
		if err := readJSON(filepath.Join(ct.DataDir, "edges.json"), &ce); err != nil {
			return nil, fmt.Errorf("城市 %s 读取 edges.json 失败: %w", ct.Code, err)
		}
		if err := readJSON(filepath.Join(ct.DataDir, "network.geojson"), &network); err != nil {
			return nil, fmt.Errorf("城市 %s 读取 network.geojson 失败: %w", ct.Code, err)
		}

		local := make(map[int64]int64, len(cn))
		for i := range cn {
			n := cn[i]
			gid := nextID
			nextID++
			local[n.ID] = gid
			if n.City == "" {
				n.City = ct.Code
			}
			n.ID = gid
			rawNodes = append(rawNodes, n)
			nodeCity[gid] = ct.Code
		}
		for _, e := range ce {
			from, okF := local[e.From]
			to, okT := local[e.To]
			if !okF || !okT {
				return nil, fmt.Errorf("城市 %s 边引用了不存在的节点 %d→%d", ct.Code, e.From, e.To)
			}
			rawEdges = append(rawEdges, graph.Edge{From: from, To: to, DistanceM: e.DistanceM, Mode: e.Mode})
		}
		cityNames[ct.Code] = ct.Name
		datas = append(datas, mergedCityData{cfg: ct, network: network, localToGlobal: local})
	}

	// 可选显式跨城边:用于没有相邻站点但有城际线路相连的城市
	if err := appendExplicitCrossCityEdges(cfg, datas, &rawEdges); err != nil {
		return nil, err
	}

	// 通用跨城重复站点去重
	remap, kept := dedupCrossCityNodes(rawNodes, nodeCity)
	keptCity := make(map[int64]string, len(kept))
	for _, n := range kept {
		keptCity[n.ID] = nodeCity[n.ID]
	}

	edges := make([]graph.Edge, 0, len(rawEdges))
	for _, e := range rawEdges {
		from, okF := remap[e.From]
		to, okT := remap[e.To]
		if !okF || !okT {
			return nil, fmt.Errorf("合并边引用了不存在的节点 %d→%d", e.From, e.To)
		}
		if from == to {
			continue
		}
		edges = append(edges, graph.Edge{From: from, To: to, DistanceM: e.DistanceM, Mode: e.Mode})
	}

	// 合并线路几何:from/to 重写为去重后的全局 ID;跨城重复的同站段只保留一份
	mergedNetwork := geo.FeatureCollection{Type: "FeatureCollection"}
	featureOwner := make(map[string]string)
	for _, cd := range datas {
		for _, f := range cd.network.Features {
			fromRaw, okF := propertyInt64(f.Properties["from"])
			toRaw, okT := propertyInt64(f.Properties["to"])
			if !okF || !okT {
				continue
			}
			fromGlobal, okF := cd.localToGlobal[fromRaw]
			toGlobal, okT := cd.localToGlobal[toRaw]
			if !okF || !okT {
				continue
			}
			from, okF := remap[fromGlobal]
			to, okT := remap[toGlobal]
			if !okF || !okT || from == to {
				continue
			}
			mode, _ := f.Properties["mode"].(string)
			key := fmt.Sprintf("%d:%d:%s", min(from, to), max(from, to), mode)
			if owner, seen := featureOwner[key]; seen && owner != cd.cfg.Code {
				continue
			}
			featureOwner[key] = cd.cfg.Code

			props := make(map[string]any, len(f.Properties)+2)
			for k, v := range f.Properties {
				props[k] = v
			}
			props["from"] = from
			props["to"] = to
			mergedNetwork.Features = append(mergedNetwork.Features, geo.Feature{
				Type:       "Feature",
				Properties: props,
				Geometry:   f.Geometry,
			})
		}
	}

	// 合并后 bbox 取各城市包围盒的并集
	union := cities[0].BBox
	for _, ct := range cities[1:] {
		union[0] = min(union[0], ct.BBox[0])
		union[1] = min(union[1], ct.BBox[1])
		union[2] = max(union[2], ct.BBox[2])
		union[3] = max(union[3], ct.BBox[3])
	}
	scope := config.CityConfig{
		Code:    joinCodes(cities),
		Name:    joinNames(cities),
		BBox:    union,
		DataDir: cities[0].DataDir,
	}
	eng, err := buildEngine(cfg, scope, kept, edges)
	if err != nil {
		return nil, err
	}
	eng.NodeCity = keptCity
	eng.CityNames = cityNames
	eng.Network = &mergedNetwork
	eng.LoadMs = time.Since(start).Milliseconds()
	return eng, nil
}

func normalizeStopName(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), ""))
}

// dedupCrossCityNodes 将不同城市间同类型、同名且相距 ≤ crossCityDedupMaxM 的站点合并。
// 返回 旧全局ID->规范全局ID 映射与保留的节点列表(规范 ID 取组内最小全局 ID,保证确定性)。
func dedupCrossCityNodes(nodes []graph.Node, nodeCity map[int64]string) (map[int64]int64, []graph.Node) {
	parent := make([]int, len(nodes))
	for i := range parent {
		parent[i] = i
	}
	var find func(int) int
	find = func(x int) int {
		if parent[x] != x {
			parent[x] = find(parent[x])
		}
		return parent[x]
	}
	union := func(a, b int) {
		ra, rb := find(a), find(b)
		if ra != rb {
			parent[ra] = rb
		}
	}

	groups := make(map[string][]int)
	for i, n := range nodes {
		key := n.Type + "\x00" + normalizeStopName(n.Name)
		groups[key] = append(groups[key], i)
	}
	for _, idxs := range groups {
		if len(idxs) < 2 {
			continue
		}
		for a := 0; a < len(idxs); a++ {
			na := nodes[idxs[a]]
			ca := nodeCity[na.ID]
			for b := a + 1; b < len(idxs); b++ {
				nb := nodes[idxs[b]]
				if nodeCity[nb.ID] == ca {
					continue
				}
				if geo.Haversine(na.Lat, na.Lon, nb.Lat, nb.Lon) <= crossCityDedupMaxM {
					union(idxs[a], idxs[b])
				}
			}
		}
	}

	canonByRoot := make(map[int]int64)
	for i, n := range nodes {
		r := find(i)
		if old, ok := canonByRoot[r]; !ok || n.ID < old {
			canonByRoot[r] = n.ID
		}
	}
	remap := make(map[int64]int64, len(nodes))
	kept := make([]graph.Node, 0, len(nodes))
	for i, n := range nodes {
		canon := canonByRoot[find(i)]
		remap[n.ID] = canon
		if n.ID == canon {
			kept = append(kept, n)
		}
	}
	return remap, kept
}

// appendExplicitCrossCityEdges 读取可选文件 <data.root>/cross_city_edges.json,
// 为没有相邻接驳站点的城市补充显式城际连接(如城际铁路/跨市巴士)。
// 文件不存在时忽略;引用了未加载城市的条目会被跳过。
func appendExplicitCrossCityEdges(cfg *config.Config, datas []mergedCityData, edges *[]graph.Edge) error {
	if cfg.Data.Root == "" {
		return nil
	}
	path := filepath.Join(cfg.Data.Root, "cross_city_edges.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("读取跨城边配置失败: %w", err)
	}
	var links []struct {
		FromCity  string  `json:"fromCity"`
		FromStop  int64   `json:"fromStop"`
		ToCity    string  `json:"toCity"`
		ToStop    int64   `json:"toStop"`
		DistanceM float64 `json:"distanceM"`
		Mode      string  `json:"mode"`
	}
	if err := json.Unmarshal(raw, &links); err != nil {
		return fmt.Errorf("解析跨城边配置失败: %w", err)
	}
	byCity := make(map[string]map[int64]int64, len(datas))
	for _, cd := range datas {
		byCity[cd.cfg.Code] = cd.localToGlobal
	}
	for i, l := range links {
		fromMap, okF := byCity[l.FromCity]
		toMap, okT := byCity[l.ToCity]
		if !okF || !okT {
			continue
		}
		from, ok1 := fromMap[l.FromStop]
		to, ok2 := toMap[l.ToStop]
		if !ok1 || !ok2 {
			return fmt.Errorf("跨城边[%d] 引用了不存在的站点: %s/%d -> %s/%d",
				i, l.FromCity, l.FromStop, l.ToCity, l.ToStop)
		}
		if l.DistanceM <= 0 || (l.Mode != "bus" && l.Mode != "metro" && l.Mode != "walk") {
			return fmt.Errorf("跨城边[%d] 参数非法(distanceM 需>0, mode 为 bus/metro/walk)", i)
		}
		*edges = append(*edges, graph.Edge{From: from, To: to, DistanceM: l.DistanceM, Mode: l.Mode})
	}
	return nil
}

// CityConnectivity 返回每个城市在同一连通分量内的其他城市 code 列表(已排序)。
// 连通关系由合并图的实际边决定(包含跨城步行接驳边与显式跨城边),不写死城市组合。
func (e *Engine) CityConnectivity() map[string][]string {
	out := make(map[string][]string, len(e.CityNames))
	parent := make(map[string]string, len(e.CityNames))
	for code := range e.CityNames {
		out[code] = []string{}
		parent[code] = code
	}
	if e.Graph == nil {
		return out
	}
	var find func(string) string
	find = func(x string) string {
		if parent[x] != x {
			parent[x] = find(parent[x])
		}
		return parent[x]
	}
	union := func(a, b string) {
		ra, rb := find(a), find(b)
		if ra != rb {
			parent[ra] = rb
		}
	}
	for id := range e.Graph.Nodes {
		c1 := e.NodeCity[id]
		if c1 == "" {
			continue
		}
		for _, arc := range e.Graph.Neighbors(id) {
			c2 := e.NodeCity[arc.To]
			if c2 == "" || c2 == c1 {
				continue
			}
			if _, ok := parent[c1]; !ok {
				parent[c1] = c1
			}
			if _, ok := parent[c2]; !ok {
				parent[c2] = c2
			}
			union(c1, c2)
		}
	}
	groups := make(map[string][]string)
	for code := range parent {
		root := find(code)
		groups[root] = append(groups[root], code)
	}
	for _, members := range groups {
		sort.Strings(members)
		for _, code := range members {
			others := make([]string, 0, len(members)-1)
			for _, m := range members {
				if m != code {
					others = append(others, m)
				}
			}
			out[code] = others
		}
	}
	return out
}

func joinCodes(cities []config.CityConfig) string {
	s := cities[0].Code
	for _, ct := range cities[1:] {
		s += "+" + ct.Code
	}
	return s
}

func joinNames(cities []config.CityConfig) string {
	s := cities[0].Name
	for _, ct := range cities[1:] {
		s += "→" + ct.Name
	}
	return s
}

func readJSON(path string, v any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, v)
}

// StationInfo 附近站点查询结果。
type StationInfo struct {
	ID        int64   `json:"id"`
	Name      string  `json:"name"`
	Type      string  `json:"type"`
	Lat       float64 `json:"lat"`
	Lon       float64 `json:"lon"`
	DistanceM float64 `json:"distanceM"`
	WalkMin   float64 `json:"walkMin"`
}

// NearbyStations 查询(lat,lon)半径 radiusM 内站点,按距离排序,最多 limit 个。
func (e *Engine) NearbyStations(lat, lon, radiusM float64, limit int) []StationInfo {
	refs := e.Index.Nearby(lat, lon, radiusM)
	out := make([]StationInfo, 0, len(refs))
	walkMPerMin := e.Cfg.Params.WalkingSpeedKmh * 1000 / 60
	for _, r := range refs {
		d := geo.Haversine(lat, lon, r.Lat, r.Lon)
		n := e.Graph.Nodes[r.ID]
		if n == nil {
			continue
		}
		out = append(out, StationInfo{
			ID: n.ID, Name: n.Name, Type: n.Type, Lat: n.Lat, Lon: n.Lon,
			DistanceM: d, WalkMin: d / walkMPerMin,
		})
	}
	// 按距离排序(插入排序,limit 很小)
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].DistanceM < out[j-1].DistanceM; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// NearestStations 距离最近的 limit 个站点,不设距离上限。
// 万级站点全量扫描 <1ms,无需空间索引。
func (e *Engine) NearestStations(lat, lon float64, limit int) []StationInfo {
	walkMPerMin := e.Cfg.Params.WalkingSpeedKmh * 1000 / 60
	out := make([]StationInfo, 0, limit)
	for _, r := range e.Stops {
		d := geo.Haversine(lat, lon, r.Lat, r.Lon)
		n := e.Graph.Nodes[r.ID]
		if n == nil {
			continue
		}
		s := StationInfo{
			ID: n.ID, Name: n.Name, Type: n.Type, Lat: n.Lat, Lon: n.Lon,
			DistanceM: d, WalkMin: d / walkMPerMin,
		}
		// 维护按距离升序的前 limit 个(插入排序)
		pos := len(out)
		for pos > 0 && out[pos-1].DistanceM > d {
			pos--
		}
		if pos == limit {
			continue
		}
		out = append(out, StationInfo{})
		copy(out[pos+1:], out[pos:])
		out[pos] = s
		if len(out) > limit {
			out = out[:limit]
		}
	}
	return out
}
