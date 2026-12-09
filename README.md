# laravel-deploy

面向 **Laravel Go**、**Laravel Rust** 与 **Laravel PHP（FrankenPHP + Octane）** 的单机与多机零停机部署及进程托管工具。

## 核心原理

```text
客户端 / Nginx（固定静态 proxy_pass 或多机 upstream，发版全程零重载）
        │
        ▼ (固定入口端口)
  laravel-deploy 守护进程（Type=notify systemd 托管，发版保持运行）
   ├── web（内置 L7 流式反代 + RWMutex 指针切流 + WaitGroup 精确排空）
   │     ├── release v1 (:51001)  ──> 切流后优雅排空在途 SSE/HTTP，最长等待 shutdown_timeout
   │     └── release v2 (:51002)  ──> 探活 /up 成功后立即承接全部新流量
   ├── worker（按配置自由定义多套队列副本，先起新确认 min_ready，再后台排空旧实例）
   ├── singleton（常驻独占进程，支持严互斥 stop-before-start 与立即切新）
   ├── cron（内置整分钟 * * * * * 调度器，每分钟对齐 xx:xx:00 在当前活跃版本下触发 schedule:run）
   └── 双发布源：
         ├── source: package  ──> 本地打包单文件 .pkg，原子覆写固定路径并解压至 data/releases/<id>
         └── source: git      ──> 服务端镜像仓 git fetch + 隔离版本目录 composer/artisan 构建
```

每个版本目录以 `WorkDir = <release_dir>` 运行，通过 `shared_dirs`（如 `storage`）软链挂载跨版本共享持久化目录，并在切换成功后原子更新 `current` 软链指向活跃版本。

## 特性

- **三套生态统一支持**：
  - **Laravel Go**：自动注入 `GOMEMLIMIT`（90% `memory_limit`）、`GOMAXPROCS` 与 `SERVER_SHUTDOWN_TIMEOUT`；
  - **Laravel Rust**：自动注入 `TOKIO_WORKER_THREADS` 与端口环境变量；
  - **Laravel PHP (FrankenPHP Octane)**：支持外部运行时 `executable`、动态分配 `{{port}}` 与 `{{admin_port}}`（自动同步 `CADDY_ADMIN`，避免多实例抢占 `2019` 端口）、自动 `.env` 软链与进程组总 RSS 统计。
- **内置整分钟 `mode: cron`（替代系统 crontab）**：
  - 按每分钟整点 `xx:xx:00` 在当前活跃版本目录下触发短生命周期任务（如 `schedule:run`），支持热切换后下一分钟自动走新版本、停机等待收尾、`without_overlapping` 与 `status` 统计。
- **多队列与多服务器角色拓扑**：
  - `services` 下所有服务名与队列组合均可自由定义，项目仅需 `web` 时无须配置队列或定时任务；
  - `deploy/targets/<target>/laravel-deploy.yaml` 支持 `hosts` 列表为每台机器指定不同服务角色（如 2 台 `web` 负载 + 1 台 `worker`/`cron` 节点），由 `primary` 节点唯一执行 `hooks` 并先行发布，其余节点按序滚动发布。
- **双发布源（`package` 与 `git`）**：
  - Go / Rust 推荐使用 `source: package` 本机交叉编译并打单文件 `.pkg` 原子上传（多机发布仅构建打包一次）；
  - PHP 推荐使用 `source: git` 在服务端隔离版本目录拉取代码并执行 `composer install` 与 `artisan optimize`。
- **崩溃自愈与 OOM/CPU 防护**：
  - 异常退出指数退避自动拉起；
  - RSS 内存巡检按进程组统计总内存，连续两次超出 `max_memory_restart` 自动触发同版本零停机自轮转；
  - Linux 下重置子进程 `oom_score_adj`，并在启用 `Delegate=yes` 时写入 cgroup v2 `memory.max` 与 `cpu.max`。

## 安装

```shell
go install github.com/runforyou-ai/laravel-deploy/cmd/laravel-deploy@latest
```

在 Go 项目内作为工具依赖：

```shell
go get -tool github.com/runforyou-ai/laravel-deploy/cmd/laravel-deploy@latest
```

## 快速开始

1. 根据技术栈选择参考配置并放置于项目根目录 `laravel-deploy.yaml`：
   - Laravel Go：[examples/laravel-go/laravel-deploy.yaml](examples/laravel-go/laravel-deploy.yaml)
   - Laravel Rust：[examples/laravel-rust/laravel-deploy.yaml](examples/laravel-rust/laravel-deploy.yaml)
   - Laravel PHP (FrankenPHP Octane)：[examples/laravel-php-frankenphp/laravel-deploy.yaml](examples/laravel-php-frankenphp/laravel-deploy.yaml)
2. 在 `deploy/targets/prod/laravel-deploy.yaml` 填写单机或 `hosts` 多机拓扑信息（多机参考：[examples/multi-server/target.laravel-deploy.yaml](examples/multi-server/target.laravel-deploy.yaml)）。
3. 初始化远程服务器（创建目录、安装 `laravel-deploy`、按节点裁剪并启用 `systemd` unit；PHP 场景需预先在服务器安装好 `frankenphp` 与 `composer`）：

```shell
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o /tmp/laravel-deploy-linux github.com/runforyou-ai/laravel-deploy/cmd/laravel-deploy
laravel-deploy init -t prod --deploy-bin /tmp/laravel-deploy-linux
```

4. 生成并配置前置 Nginx（`laravel-deploy render -t prod --nginx` 在多机 `web` 节点下自动生成 `upstream` 负载均衡配置）。
5. 执行零停机发布：

```shell
laravel-deploy deploy -t prod
```

## 配置说明

### `laravel-deploy.yaml` 顶层字段

| 字段 | 说明 | 默认值 |
| :--- | :--- | :--- |
| `app` | 应用标识（小写字母、数字、`-`、`_`） | 必填 |
| `runtime` | 运行时类型：`go`、`rust`、`php`、`generic` | `go` |
| `source` | 发布源类型：`package`（单文件包）或 `git`（服务端 Git 隔离目录） | `package` |
| `executable` | 可执行文件路径（相对路径指版本目录内文件，绝对路径或命令名指宿主机运行时） | `package` 时回退 `build.binary` |
| `package_path` | 本机/服务端单文件应用包固定路径 | `<config_dir>/<app>.pkg` |
| `data_dir` | 存放 `releases/`、`shared/`、`repo/`、`state.json`、`admin.json` 的目录 | `<config_dir>/data` |
| `current_link` | 固定指向当前活跃版本目录的原子软链路径 | `<config_dir>/current` |
| `env_file` | 展开注入子进程的 `.env` 文件路径 | 空 |
| `shared_dirs` | 跨版本共享持久化目录列表（如 `["storage"]`） | `[]` |
| `symlink_env` | 是否在版本目录内建立 `.env` 软链指向 `env_file` | `php` 时 `true`，其余 `false` |
| `keep_releases` | 自动清理时保留的历史版本目录数量 | `5` |
| `max_draining` | 允许同时排空的旧版本实例数上限 | `3` |
| `memory_check_interval` | RSS 内存巡检周期 | `10s` |

### `services.<name>` 字段与模板占位符

在 `command` 参数列表与 `env` 值中可使用以下动态占位符：
- `{{release_dir}}`：当前版本目录绝对路径
- `{{shared_dir}}`：持久化共享根目录绝对路径
- `{{host}}`：分配给实例的本地监听地址（`127.0.0.1`）
- `{{port}}`：分配给实例的本地回环监听端口
- `{{admin_port}}`：为 PHP Octane 等带内置管理端口的服务分配的独立回环端口

| 字段 | 说明 | 默认值 |
| :--- | :--- | :--- |
| `mode` | 进程模式：`web`、`worker`、`singleton`、`cron` | 必填 |
| `executable` | 覆盖顶层 `executable` | 继承顶层 |
| `command` | 传给可执行文件的启动参数数组（支持占位符） | `[]` |
| `env` | 服务级额外环境变量映射（支持占位符） | `{}` |
| `replicas` | 实例副本数（`singleton` 与 `cron` 固定为 `1`） | `1` |
| `listen` | `web` 模式绑定的固定入口地址 | `web` 必填 |
| `port_env` / `host_env` | 注入给子进程的端口与监听地址变量名 | `SERVER_PORT` / `SERVER_HOST` |
| `health_path` | `web` 模式 HTTP 探活路径（期望 2xx） | `/up` |
| `health_timeout` / `health_interval` | 探活超时时间与轮询间隔 | `30s` / `200ms` |
| `streaming` | `true` 时反代设置 `FlushInterval: -1` | `true` |
| `min_ready` | `worker` / `singleton` 启动稳定观察时长 | `2s` |
| `wait_drain_before_start` | `singleton` 是否先等待旧实例退出再起新实例 | `true` |
| `interval` | `cron` 模式触发间隔（`1m` 时自动对齐整分钟 `xx:xx:00`） | `1m` |
| `without_overlapping` | `cron` 模式上一轮未退出时是否跳过本轮 | `false` |
| `shutdown_timeout` | 优雅停机/排空最长等待时长（`cron` 模式兼作单次任务超时上限） | `30s`（`cron` 默认 `5m`） |
| `memory_limit` | 内存限额（如 `512MiB`），写入 cgroup v2 并对 `go` 注入 `GOMEMLIMIT` | `0` |
| `max_memory_restart` | 进程组 RSS 软阈值，连续两次超限触发同版本零停机自轮转 | `0` |
| `cpu_cores` | CPU 核数限额，写入 cgroup v2 并注入 `GOMAXPROCS` / `TOKIO_WORKER_THREADS` | `0` |
| `nice` | 子进程调度优先级（`-20` 至 `19`） | `0` |
| `oom_score_adj` | Linux 子进程 `/proc/<pid>/oom_score_adj` 值 | `0` |
| `log_file` | 独立日志文件路径（自动 20MiB 轮转，默认输出至 stdout/stderr） | 空 |

## 常用命令

```shell
# 本地构建与单机托管
laravel-deploy pack [-c laravel-deploy.yaml] [-o app.pkg]
laravel-deploy serve [-c laravel-deploy.yaml]
laravel-deploy reload [-c laravel-deploy.yaml] [--package app.pkg] [--ref main]
laravel-deploy rollback [-c laravel-deploy.yaml] [--release <id>]
laravel-deploy status [-c laravel-deploy.yaml] [--json]
laravel-deploy exec [-c laravel-deploy.yaml] -- migrate --force
laravel-deploy install [-c laravel-deploy.yaml] [--user omi]

# 远程单机 / 多机部署与节点点控
laravel-deploy init -t prod [--host web-1] [--deploy-bin /tmp/laravel-deploy-linux]
laravel-deploy deploy -t prod [--host web-2] [--package app.pkg] [--ref v1.2.3] [--skip-build]
laravel-deploy status -t prod [--host worker-1] [--json]
laravel-deploy reload -t prod [--host web-1] [--ref main]
laravel-deploy rollback -t prod [--host web-1]
laravel-deploy logs -t prod [--host worker-1] -f -n 200
laravel-deploy exec -t prod [--host web-1] -- route:list
laravel-deploy run migrate -t prod [--host web-1]
laravel-deploy render -t prod --systemd --nginx
```

## 跨平台与 Windows Server 扩展架构

第一版完整支持 Linux（生产）与 macOS（本地开发测试），全部操作系统相关实现均收口在 `internal/platform/` 包中：

- `internal/platform/platform.go`：定义统一接口 `StartOptions`、`Process`、`StartProcess`、`NotifyReady`、`NotifyReloading`、`NotifyStopping`。
- `internal/platform/process_unix.go` / `process_linux.go` / `process_darwin.go`：Unix 进程组隔离、`SIGTERM`/`SIGKILL`、进程组总 RSS 统计、cgroup v2 `memory.max`/`cpu.max` 与 `sd_notify`。
- `internal/platform/process_windows.go`：保留完整编译签名占位（`GOOS=windows GOARCH=amd64 go build ./...` 可直接通过）。后续接入 Windows Server 时，只需在该文件实现：
  1. `AllocConsole` + `CREATE_NEW_PROCESS_GROUP` + `GenerateConsoleCtrlEvent(CTRL_BREAK_EVENT, pid)` 优雅停机信号；
  2. Windows Job Object 进程树回收及 `JOB_OBJECT_LIMIT_JOB_MEMORY` / `JobObjectCpuRateControlInformation` 硬限额；
  3. `GetProcessMemoryInfo` 进程组 RSS 读取；
  4. `golang.org/x/sys/windows/svc` 系统服务生命周期适配。
