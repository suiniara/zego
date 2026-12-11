# Service Starter

基于 [`github.com/suiniara/zego`](https://github.com/suiniara/zego) 构建的生产级 Go 服务起点（由 `gonew` 派生，零配置文件即可启动）。

## 快速开始

```bash
go run .
```

常用运维与校验命令：

```bash
go run . -version
go run . -check-config -config configs/config.example.yaml
go run . -print-config -config configs/config.example.yaml
go vet ./...
go test -race ./...
```

纯命令行模式（禁用诊断 HTTP 服务与日志落盘）：

```bash
ZEGO_DIAG__ENABLED=false ZEGO_LOG__DIR=off go run .
```

## 配置优先级与扩展

配置通过 `github.com/suiniara/zego/config`（基于 `koanf/v2` 与 `ozzo-validation/v4`，使用 `koanf` / `json` 标签）按以下优先级由低到高合并，并依次执行 `Normalizer.Normalize()` 与 `Validate() error`：

1. 代码内置默认值（字段参考 [`configs/config.example.yaml`](configs/config.example.yaml)）
2. 配置文件：`-config` 显式指定，或自动探测当前目录的 `config.yaml` / `config.yml` / `config.toml` / `config.json`
3. `.env` 文件（若存在，仅读取匹配前缀的键，不修改 `os.Environ`）
4. `ZEGO_` 前缀环境变量（双下划线 `__` 映射层级分隔符 `.`，例如 `ZEGO_LOG__LEVEL=debug`）

常用命令行标志：

- `-strict`：启用严格键检查（配置文件、`.env` 或带前缀环境变量中出现拼写错误或未知键时立即报错）。
- `-check-config`：隐含启用 `-strict`，校验配置通过后输出 `config ok` 并退出。
- `-print-config`：输出脱敏后的最终生效 JSON 配置（`Secret` 字段显示为 `[REDACTED]`）并退出。

如需扩展应用自定义配置字段或使用独立环境变量前缀，可在结构体中嵌入基础配置，实现 `Validate() error`（如调用 `validation.ValidateStruct`），再调用 `config.LoadInto(configPath, "MYAPP_", defaults, opts...)`：

```go
type AppConfig struct {
	Log     logger.Config        `koanf:"log" json:"log"`
	Diag    diag.Config          `koanf:"diag" json:"diag"`
	Runtime config.RuntimeConfig `koanf:"runtime" json:"runtime"`
	Service MyServiceConfig      `koanf:"service" json:"service"`
}
```

## 升级基础底座

底座能力（`buildinfo`、`config`、`diag`、`logger`、`runtimex`、`runx`）通过标准 Go Module 管理，升级只需执行：

```bash
go get github.com/suiniara/zego@latest && go mod tidy
```

## 优雅停机与安全兜底

- 收到首个 `SIGINT` / `SIGTERM` 后立即交还信号处理权（二次按 `Ctrl+C` 可由系统直接强退），同时将 `/readyz` 置为 `503` 并等待 `runtime.shutdown_drain_delay`（默认 `0s`）后再通知服务退出。
- 业务排空与诊断 HTTP 服务分别受 `runtime.shutdown_timeout`（默认 `15s`）和 `diag.shutdown_timeout`（默认 `5s`）超时约束，最后按逆序恢复 `slog` / `log` / `zap` 全局引用并刷新异步缓冲落盘。
- `runx.Context` / `runx.Shutdown` / `runx.HTTPServer` / `runx.Every` 会捕获 Actor panic 转为 `*runx.PanicError`，避免进程直接暴毙导致日志缓冲丢失。

## 诊断与可观测端点（默认 `127.0.0.1:6060`）

诊断服务挂载在独立 `http.ServeMux`，不污染全局 `http.DefaultServeMux`（`diag` 初始化时会隔离 `pprof` 与 `expvar` 默认注册的全局路由）：

| 端点 | 用途 | 常用命令 |
| --- | --- | --- |
| `/debug/` | 诊断端点导航索引页 | `curl -s http://127.0.0.1:6060/debug/` |
| `/debug/pprof/*` | CPU / Heap / Goroutine 剖析 | `go tool pprof -http=:8081 http://127.0.0.1:6060/debug/pprof/profile?seconds=15` |
| `/debug/flightrecorder` | 下载最近 5 秒调度黑匣子轨迹 | `curl -s http://127.0.0.1:6060/debug/flightrecorder -o trace.out && go tool trace trace.out` |
| `/debug/buildinfo` | JSON 构建版本与 VCS 元数据 | `curl -s http://127.0.0.1:6060/debug/buildinfo` |
| `/debug/runtime` | JSON 运行时内存/GC/GOMEMLIMIT 快照 | `curl -s http://127.0.0.1:6060/debug/runtime` |
| `/debug/vars` | 标准库 `expvar` 指标 | `curl -s http://127.0.0.1:6060/debug/vars` |
| `/debug/log/level` | 在线查询/修改日志级别 | `curl -X PUT -d '{"level":"debug"}' http://127.0.0.1:6060/debug/log/level` |
| `/healthz` / `/livez` | 存活探针（支持 `?verbose`、`?nocache=1`） | `curl -i "http://127.0.0.1:6060/livez?verbose"` |
| `/readyz` | 就绪探针（停机瞬间自动切为 `503`，支持 `?verbose`） | `curl -i "http://127.0.0.1:6060/readyz?verbose"` |
