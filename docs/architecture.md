# 系统架构

```mermaid
flowchart LR
    A["前端<br/>Vue 3 + TypeScript + Vite + Leaflet"]
    B["后端<br/>Go + Gin"]

    A -->|"HTTP / REST API"| B

    subgraph FE["前端职责"]
        A1["地图显示"]
        A2["点击 / 搜索选点"]
        A3["时间参数设置"]
        A4["等时圈 GeoJSON 渲染"]
        A5["交通线路显示"]
    end

    subgraph BE["后端职责"]
        B1["API / REST 路由"]
        B2["Service / 可达性引擎"]
        B3["Graph / 建图 + 多源 Dijkstra"]
        B4["Geo / 距离 + 空间索引 + GeoJSON"]
        B5["Config / 参数配置"]
    end

    A -.-> FE
    B -.-> BE

    subgraph DATA["城市数据"]
        C1["city.json"]
        C2["nodes.json"]
        C3["edges.json"]
        C4["network.geojson"]
    end

    B -->|"启动时加载"| DATA

    subgraph PROC["数据预处理"]
        D1["CPTOND-2025 Shapefile"]
        D2["按城市提取"]
        D3["数据清洗与标准化"]
        D4["生成图数据"]
    end

    PROC --> DATA
```

## 职责划分

| 层              | 技术                | 职责                                                                  |
| --------------- | ------------------- | --------------------------------------------------------------------- |
| data-processing | Python + GeoPandas  | 读取 CPTOND Shapefile, 按指定城市提取和清洗数据,生成 nodes/edges JSON |
| backend         | Go + Gin            | 启动时加载图数据进内存;图算法、可达性计算、REST API、GeoJSON 输出     |
| frontend        | Vue3 + TS + Leaflet | 地图显示、选点交互、参数设置、结果渲染                                |

## 关键设计

- **图数据内存常驻**:启动时一次性加载,查询路径上无数据库/磁盘 IO(系统不引入数据库)
- **参数全部可配置**:`backend/config/config.json`,不写死在代码
- **TEST DATA 回退**:`data/` 下无真实数据时自动回退 `data/test/`(合成测试网络),
  API 与前端均明确标注 `testData=true`
- **单进程单二进制**:`backend/server.exe -config config/config.json`

## API 一览

| 方法 | 路径                                                           | 说明                                                                                                  |
| ---- | -------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------- |
| GET  | /api/health                                                    | 健康检查(分城市返回节点/弧数、是否测试数据)                                                           |
| GET  | /api/cities                                                    | 当前支持的城市(code/name/bbox)                                                                        |
| GET  | /api/geocode?city=&q=                                          | 地址搜索(代理 Nominatim,限定城市 bbox;需网络,可配代理)                                                |
| GET  | /api/stations/nearby?city=&latitude=&longitude=&radius=&limit= | 附近站点(按距离排序)                                                                                  |
| POST | /api/isochrone                                                 | `{city?, latitude, longitude, maxTime, includeNetwork?}` → 可达区域 GeoJSON，可选返回可达交通线路网络 |

## 多城市架构(城市即配置)

```mermaid
flowchart TD
    A["data.root"]
    A --> B["扫描 data/<city>/"]

    B --> C["读取各城市 city.json"]

    C --> D["自动发现城市配置"]

    D --> E1["City A Engine"]
    D --> E2["City B Engine"]
    D --> E3["City C Engine"]

    E1 --> F1["nodes + edges + network"]
    E2 --> F2["nodes + edges + network"]
    E3 --> F3["nodes + edges + network"]

    G["API 请求中的 city 参数"] --> H["选择对应 Engine"]
```

- **数据目录按城市隔离**:`data/<city>/nodes.json + edges.json`
- **新增城市成本 = 一份预处理数据,无需修改配置**,预处理/建图/Dijkstra/等时圈代码零修改
- 后端启动时自动发现并逐城市加载独立 Engine; city 参数(请求体或 query)选择城市,缺省取自动发现列表中的第一个城市
- 业务代码无城市硬编码;坐标范围校验用各城市自身 bbox

### 跨城市通勤(全局连通网络,通用实现)

`service.LoadMerged(cfg, cities)` 在启动时把全部已加载城市合并进**同一张全局图**,
不写死任何城市组合:

- 各城市数据使用本地 ID,合并时统一重映射到全局 ID 空间,避免冲突
- **跨城重复站点去重**:不同城市间同类型、同名且相距 ≤ 30m 的站点合并为一个节点
- **跨城连通自动发现**:`graph.Build` 对全局节点按 `walkLinkMaxM` 生成步行接驳边,
  城市边界站点接近即自然连通;另支持可选显式跨城边文件
  `<data.root>/cross_city_edges.json`(城际铁路/跨市巴士预留)
- `network.geojson` 的 `from/to` 重写为去重后的全局 ID 后合并,跨城线路可正常叠加显示
- 启动时遍历全局图跨城弧做并查集,得到每个城市的 `connectedWith` 连通组
- API:`POST /api/isochrone` 新增可选 `scope`——`city`(默认,仅本城)或
  `connected`(在全局连通图上计算,自动跨到任意连通城市),响应新增 `scope` 与
  按城市拆分的 `reachedCities` 统计
- 前端「自动跨城分析」开关默认关闭;城市下拉框仅作为地图视角与地名搜索范围

## 数据流

```mermaid
flowchart TD
    A["CPTOND 原始数据"]
    --> B["数据预处理"]

    B --> C["nodes.json"]
    B --> D["edges.json"]
    B --> E["network.geojson"]

    C --> F["交通网络图"]
    D --> F

    U["用户起点<br/>经纬度 + 最大时间"]
    --> G["NearestStations()"]

    F --> G
    G --> H["附近站点<br/>多源起点"]

    H --> I["多源接入成本<br/>步行时间 + 换乘惩罚"]

    I --> J["MultiSourceDijkstra()"]

    F --> J

    J --> K["times<br/>可达站点 + 到达时间"]

    K --> L["ComputeCells()"]
    L --> M["等时圈网格"]
    M --> N["CellsToGeoJSON()"]
    N --> O["等时圈 GeoJSON"]

    K --> P["ReachableNetwork()"]
    E --> P
    P --> Q["可达公交/地铁线路 GeoJSON"]

    O --> R["Leaflet"]
    Q --> R

    R --> S["Web 地图可视化"]
```
