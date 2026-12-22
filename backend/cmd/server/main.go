// 公共交通可达区域分析系统 后端入口。
// 启动时把所有已配置城市的图数据加载进内存,提供 REST API 与内嵌前端页面。
package main

import (
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"backend/internal/api"
	"backend/internal/config"
	"backend/internal/service"
	"backend/web"
)

func main() {
	cfgPath := flag.String("config", "config/config.json", "配置文件路径")
	openBrowser := flag.Bool("open", true, "启动后自动打开浏览器")
	flag.Parse()

	cfg, err := config.Load(resolvePath(*cfgPath))
	if err != nil {
		log.Fatalf("加载配置失败: %v", err)
	}

	// 逐城市加载;全部失败才回退 TEST DATA
	engines := make(map[string]*service.Engine, len(cfg.Cities))
	loadedCities := make([]config.CityConfig, 0, len(cfg.Cities))
	var failed []string
	for _, ct := range cfg.Cities {
		eng, err := service.LoadCity(cfg, ct)
		if err != nil {
			log.Printf("[warn] 跳过城市 %s: %v", ct.Name, err)
			failed = append(failed, ct.Code)
			continue
		}
		engines[ct.Code] = eng
		loadedCities = append(loadedCities, ct)
		fmt.Printf("[city] %-8s %d 节点 / %d 弧,加载 %dms,目录 %s\n",
			ct.Code, eng.Graph.NodeCount(), eng.Graph.ArcCount(), eng.LoadMs, ct.DataDir)
	}
	if len(engines) == 0 {
		log.Printf("⚠⚠⚠  所有城市数据均缺失,回退 TEST DATA(合成测试网络)!")
		scope := cfg.Cities[0]
		eng, err := service.LoadFallback(cfg, scope)
		if err != nil {
			log.Fatalf("回退数据也不可用: %v", err)
		}
		engines[scope.Code] = eng
		loadedCities = []config.CityConfig{scope}
	}

	// 全局连通网络:仅加载了一个城市时直接复用该引擎,否则合并全部已加载城市。
	// 城市之间是否连通由合并图的真实边(步行接驳/显式跨城边/同站去重)决定。
	var global *service.Engine
	if len(loadedCities) == 1 {
		global = engines[loadedCities[0].Code]
	} else {
		merged, err := service.LoadMerged(cfg, loadedCities)
		if err != nil {
			log.Printf("[warn] 全局连通网络构建失败,跨城分析不可用: %v", err)
		} else {
			global = merged
			fmt.Printf("[merged] 全局连通网络 %d 节点 / %d 弧,合并加载 %dms\n",
				merged.Graph.NodeCount(), merged.Graph.ArcCount(), merged.LoadMs)
		}
	}

	r := api.NewRouter(cfg, engines, global)
	serveFrontend(r)
	addr := fmt.Sprintf("127.0.0.1:%d", cfg.Server.Port)
	url := "http://" + addr
	fmt.Printf("后端启动: %s  (GET /api/health,城市数 %d)\n", url, len(engines))
	if *openBrowser {
		go openURLWhenReady(url, addr)
	}
	if err := r.Run(addr); err != nil {
		log.Fatalf("服务启动失败: %v", err)
	}
}

// resolvePath 优先使用当前工作目录下的相对路径,不存在时再相对可执行文件目录解析,
// 使发布包中的 exe 从任意目录双击/启动都能找到 config 与 data。
func resolvePath(p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	if _, err := os.Stat(p); err == nil {
		return p
	}
	if exe, err := os.Executable(); err == nil {
		alt := filepath.Join(filepath.Dir(exe), p)
		if _, err := os.Stat(alt); err == nil {
			return alt
		}
	}
	return p
}

// serveFrontend 将内嵌的 frontend/dist 作为静态站点提供;未知的非 API 路径回退到 index.html。
func serveFrontend(r *gin.Engine) {
	dist, err := fs.Sub(web.Dist, "dist")
	if err != nil {
		log.Fatalf("前端资源不可用: %v", err)
	}
	files := http.FileServer(http.FS(dist))
	r.NoRoute(func(c *gin.Context) {
		if c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead {
			c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
			return
		}
		if strings.HasPrefix(c.Request.URL.Path, "/api/") {
			c.JSON(http.StatusNotFound, gin.H{"error": "接口不存在"})
			return
		}
		name := strings.TrimPrefix(path.Clean(c.Request.URL.Path), "/")
		if name != "" && name != "." {
			if f, err := dist.Open(name); err == nil {
				info, statErr := f.Stat()
				f.Close()
				if statErr == nil && !info.IsDir() {
					files.ServeHTTP(c.Writer, c.Request)
					return
				}
			}
		}
		c.Request.URL.Path = "/"
		files.ServeHTTP(c.Writer, c.Request)
	})
}

// openURLWhenReady 等待服务端口就绪后用系统默认浏览器打开地址。
func openURLWhenReady(url, addr string) {
	for i := 0; i < 50; i++ {
		conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err == nil {
			conn.Close()
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	if err := cmd.Start(); err != nil {
		log.Printf("[warn] 无法自动打开浏览器,请手动访问 %s: %v", url, err)
	}
}
