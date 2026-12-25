# Software Dependency Map

```mermaid
flowchart TD
  User([Browser / QGIS / MCP client]) --> CF[AWS CloudFront + WAF]
  CF --> Nginx[nginx on origin-simplemap.safecast.org<br/>Let's Encrypt cert]
  Nginx -->|8765 HTTP| Bin
  Nginx -->|3333 MCP| Bin

  subgraph Bin[safecast-new-map - single Go binary, systemd]
    Web[Web/API + /ogc]:::n
    MCP[MCP server<br/>mcp-go]:::n
    Chat[AI assistant /api/chat]:::n
    Fetch[Safecast fetcher + realtime]:::n
    Analytics[Analytics]:::n
  end

  Bin --> PG[(PostgreSQL 16<br/>pgx)]
  Analytics --> DL[(DuckDB + DuckLake<br/>catalog in PG, Parquet files)]
  DL --> PG

  Fetch --> SCAPI[api.safecast.org]
  Fetch --> TT[ttserve device-log / devices]
  Web --> Nom[Nominatim geocoding]
  Web --> Meteo[Open-Meteo]
  Web --> Elev[Elevation service]
  Chat --> Claude[api.anthropic.com]
  Chat -.optional local.-> LLM[Jan / llama.cpp]
  Bin --> SMTP[Gmail SMTP]

  Browser2([Browser page]) --> Tiles[OSM tiles / Google tiles]
  Browser2 --> CDN[unpkg + jsDelivr:<br/>Leaflet.markercluster, Chart.js,<br/>zoom plugin, hammerjs, sortablejs]

  GH[GitHub + Codeberg mirror] -.manual build/rsync via SSH.-> Bin
  classDef n fill:#eef,stroke:#88a
```

## Go modules (go.mod, direct)
| Module | Used for |
|---|---|
| duckdb/duckdb-go/v2 | analytics (build tag `duckdb`) |
| jackc/pgx/v5 | PostgreSQL |
| mattn/go-sqlite3, modernc.org/sqlite | SQLite |
| mark3labs/mcp-go | MCP server |
| swaggo/swag, http-swagger | API docs |
| hashicorp/golang-lru/v2 | caches |
| vmihailenco/msgpack/v5 | serialization |
| skip2/go-qrcode | QR codes |
| golang.org/x/crypto | auth |

## Runtime / external services
PostgreSQL 16, nginx, CloudFront/WAF, systemd, Safecast API, ttserve, Nominatim, Open-Meteo, Anthropic API, Gmail SMTP, OSM/Google tiles, CDN JS libs, optional Jan/llama.cpp.
