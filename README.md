# zego

生产级、零业务假设的 Go 基础运行期底座与 `gonew` 服务骨架：

- **根模块 (`github.com/suiniara/zego`)**：可独立引入并按语义化版本持续升级的基础库（`buildinfo`、`config`、`diag`、`logger`、`runtimex`、`runx`）。
- **骨架子模块 (`github.com/suiniara/zego/starter`)**：位于 [`starter/`](starter/) 的轻量级可执行起点，供 Go 官方 `gonew` 工具拉取派生新服务；`starter/go.mod` 不包含任何本地 `replace`。
- **根目录 [`go.work`](go.work)**：通过 `use (. ./starter)` 在本仓库内实现零 `replace` 本地联调与联合测试。

## 仓库结构

```text
zego/
├── .editorconfig               # 跨编辑器统一的 LF 换行与缩进约定
├── .gitattributes
├── .gitignore
├── .golangci.yaml
├── go.work                     # 本地多模块联调工作区 (. 与 ./starter)
├── go.mod                      # module github.com/suiniara/zego
├── buildinfo/                  # 基于 sync.OnceValue + ReadBuildInfo 的构建元数据（含 GOOS/GOARCH/ShortCommit/slog.LogValuer）
├── config/                     # koanf 多源合并 + ozzo-validation/v4 + LoadInto（严格键检查/Secret/SecretFile/脱敏导出）
├── diag/                       # 独立诊断服务：pprof / expvar / FlightRecorder / buildinfo / runtime / 动态调级 / 并发探针
├── logger/                     # zap 异步缓冲日志 + AtomicLevel 动态调级 + slog 桥接 + Context 透传 + 分级轮转 + crash.log
├── runtimex/                   # cgroup GOMEMLIMIT (automemlimit) 与 mutex/block 剖析采样统一应用
├── runx/                       # oklog/run 编排增强：信号摘流、超时排空、HTTPServer Actor、Every 定时抖动循环与 Panic 恢复
└── starter/                    # module github.com/suiniara/zego/starter (gonew 模板)
    ├── configs/
    │   └── config.example.yaml
    ├── .editorconfig
    ├── .gitattributes
    ├── .gitignore
    ├── .golangci.yaml
    ├── go.mod
    ├── main.go
    └── README.md
```

## 本地开发与全仓校验

在仓库根目录直接运行示例起点（零配置文件即可启动）：

```bash
go run ./starter
```

常用运维命令与全工作区校验：

```bash
go run ./starter -version
go run ./starter -check-config -config starter/configs/config.example.yaml
go run ./starter -print-config -config starter/configs/config.example.yaml
go work sync
go vet work
go test -race -shuffle=on work
```

## 使用 `gonew` 创建新项目

先安装 Go 官方 `gonew` 工具：

```bash
go install golang.org/x/tools/cmd/gonew@latest
```

### 1. 创建单个独立服务

```bash
gonew github.com/suiniara/zego/starter@latest example.com/myservice
cd myservice
go mod tidy
go run .
```

### 2. 创建多服务 `go.work` 工作区

```bash
mkdir acme && cd acme
go work init
gonew github.com/suiniara/zego/starter@latest example.com/acme/apps/billing apps/billing
gonew github.com/suiniara/zego/starter@latest example.com/acme/apps/worker apps/worker
go work use ./apps/billing ./apps/worker
go vet work
```

## 在下游项目中升级与本地联调

下游服务通过标准 Go Module 管理底座依赖，直接升级版本即可：

```bash
go get github.com/suiniara/zego@v0.1.0 && go mod tidy
```

如果在本地同时修改 `zego` 底座和下游服务，只需在下游项目临时启用 `go.work` 联调（完成后移除即可，勿提交临时本地路径）：

```bash
go work init . ../zego
```

## `zego` 多模块发版流程

`zego` 仓库包含根模块和 `starter` 子模块，发版时严格按以下顺序打 Tag（确保 `starter/go.mod` 引用的根模块版本已在远端可见；在首次发布 `v0.1.0` 前，`starter/go.mod` 会故意省略 `github.com/suiniara/zego` 依赖行，以保证本地 `go.work` 完全离线可用，步骤 2 会在打 `starter/v0.1.0` 前自动写入真实版本号与 `go.sum` 校验和）：

1. 发布并推送根模块 Tag：

   ```bash
   git tag v0.1.0 && git push origin v0.1.0
   ```

2. 更新 `starter/` 指向刚发布的根模块版本并提交：

   ```bash
   cd starter
   GOWORK=off go get github.com/suiniara/zego@v0.1.0
   GOWORK=off go mod tidy
   cd ..
   git add starter/go.mod starter/go.sum && git commit -m "chore(starter): bump zego to v0.1.0"
   ```

3. 发布并推送 `starter` 子模块 Tag：

   ```bash
   git tag starter/v0.1.0 && git push origin starter/v0.1.0
   ```

> 若托管在私有仓库，使用 `gonew` 和 `go get` 前请先配置：`go env -w GOPRIVATE=github.com/suiniara/zego`。

## 核心能力说明

### 1. 配置优先级、严格检查与密钥保护 (`config`)

`config` 包基于 `koanf/v2` 与 `ozzo-validation/v4`，按以下顺序由低到高合并配置，并在加载后依次调用 `Normalizer.Normalize()` 与 `Validate() error`：

1. 代码内置默认值（字段见 [`starter/configs/config.example.yaml`](starter/configs/config.example.yaml)）
2. 配置文件：`-config` 显式指定，或自动探测当前目录 `config.yaml` / `config.yml` / `config.toml` / `config.json`
3. `.env` 文件（若存在，仅合并匹配前缀的键，不污染 `os.Environ`；支持 `WithDisableDotEnv()` 与 `WithDotEnvPath(path)`）
4. `ZEGO_` 前缀环境变量（双下划线 `__` 映射层级分隔符 `.`，例如 `ZEGO_LOG__LEVEL=debug`）

进阶特性：

- **严格键校验 (`WithStrictKeys()`)**：传入 `-strict` 或 `-check-config` 时，若配置文件、`.env` 或带前缀环境变量中出现未定义/拼错的键，将直接报错拦截。
- **密钥与文件凭据 (`Secret` / `SecretFile`)**：`Secret` 在打印与序列化（含 `MarshalRedactedJSON` / `-print-config`）时自动脱敏为 `[REDACTED]`；`SecretFile` 用于读取挂载凭据文件（如 K8s/Docker Secret）并在校验阶段检查文件可读性。
- **自定义配置扩展**：组合结构体并调用 `config.LoadInto(configPath, "MYAPP_", defaults, opts...)`。

### 2. 日志、`slog` 桥接与动态调级 (`logger`)

- **动态级别 (`NewWithLevel`)**：返回 `zap.AtomicLevel`，通过 `diagSrv.RegisterLogLevel(logLevel)` 可在线动态查看或修改日志级别，同时生效于终端日志与 `info.log` / `error.log`。
- **标准库统一路由**：默认接管 `zap.ReplaceGlobals`、`log`（`RedirectStdLog`）以及 `log/slog.Default()`（通过 `NewSlogHandler` 保留 group/attr 结构与 caller），退出时按逆序完整恢复；可通过 `WithDisableGlobal()` 禁用全局替换。
- **灵活输出与 Context**：提供 `Config.FileLoggingEnabled()`、`Config.DisableConsole`、`WithConsoleOutput(w)` 与 `IntoContext` / `FromContext` / `With`。

### 3. 优雅停机、HTTP 与定时编排 (`runx` + `runtimex`)

1. **立即释放 OS 信号与二次强退**：`runx.SignalHandler` 收到首个 `SIGINT`/`SIGTERM` 时立即注销信号监听，若排空期间再次按 `Ctrl+C` 将直接由操作系统原生强退。
2. **就绪探针先行摘流**：`OnSignal` 第一时间将 `/readyz` 置为 `503`，并等待 `runtime.shutdown_drain_delay`（默认 `0s`，K8s 场景可按需设 `5s~10s`）后再通知各业务 Actor 退出。
3. **限时排空与日志刷盘**：业务退出走 `runx.Shutdown`（受 `runtime.shutdown_timeout` 约束，默认 `15s`），诊断 HTTP 服务受 `diag.shutdown_timeout`（默认 `5s`）约束，随后 `defer closeLog()` 刷空 `zap` 内存缓冲。
4. **协程 Panic 保护与通用原语**：`runx.Context`、`runx.Shutdown`、`runx.HTTPServer` / `runx.HTTPServerListener` 与 `runx.Every`（带抖动与 `Immediate` 支持）均内置 `*runx.PanicError` 恢复。
5. **运行期调优 (`runtimex.Apply`)**：统一应用 cgroup `GOMEMLIMIT` 与 mutex/block 剖析采样率（Go 1.25+ 已原生支持容器 `GOMAXPROCS` 感知，无需再引入 `automaxprocs`）。

纯命令行工具可关闭诊断端口与文件落盘：

```bash
ZEGO_DIAG__ENABLED=false ZEGO_LOG__DIR=off go run ./starter
```

## 诊断与可观测端点（默认 `127.0.0.1:6060`）

> **注意**：`diag` 包会在 `init()` 中重置 `http.DefaultServeMux = http.NewServeMux()`，从而将标准库 `net/http/pprof` 和 `expvar` 在初始化时注册的路由从全局 Mux 中彻底隔离，仅通过 `diag` 的私有 `ServeMux` 对外提供。如果业务代码在 `diag` 初始化之前向全局 `http.DefaultServeMux` 注册过路由，需注意这一重置行为（推荐使用显式 `http.NewServeMux()` 与 `runx.HTTPServer`）。

支持通过 `diagSrv.Handle(pattern, handler)` 挂载自定义路由，或调用 `diagSrv.Run(ctx)` 在非 `oklog/run` 场景直接运行：

| 端点 | 用途 | 常用命令 / 说明 |
| --- | --- | --- |
| `/debug/` | 诊断端点导航索引页 | `curl -s http://127.0.0.1:6060/debug/` |
| `/debug/pprof/*` | CPU / Heap / Goroutine 剖析 | `go tool pprof -http=:8081 http://127.0.0.1:6060/debug/pprof/profile?seconds=15` |
| `/debug/flightrecorder` | 下载最近 5 秒调度黑匣子轨迹 | `curl -s http://127.0.0.1:6060/debug/flightrecorder -o trace.out && go tool trace trace.out` |
| `/debug/buildinfo` | JSON 构建版本与 VCS 元数据 | `curl -s http://127.0.0.1:6060/debug/buildinfo` |
| `/debug/runtime` | JSON 运行时内存/GC/GOMEMLIMIT 快照 | `curl -s http://127.0.0.1:6060/debug/runtime` |
| `/debug/vars` | 标准库 `expvar` 运行时导出指标 | `curl -s http://127.0.0.1:6060/debug/vars` |
| `/debug/log/level` | 在线查询或动态调整日志级别 | `curl -X PUT -d '{"level":"debug"}' http://127.0.0.1:6060/debug/log/level` |
| `/healthz` / `/livez` | 存活探针（支持并发 `RegisterLiveCheck`、`?verbose`、`?nocache=1`） | `curl -i "http://127.0.0.1:6060/livez?verbose"` |
| `/readyz` | 就绪探针（停机瞬间自动切为 `503`；支持并发检查、`?verbose`、缓存） | `curl -i "http://127.0.0.1:6060/readyz?verbose"` |
