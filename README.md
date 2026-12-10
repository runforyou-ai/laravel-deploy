# laravel-deploy

面向 **Laravel Go**、**Laravel Rust** 与 **Laravel PHP（FrankenPHP + Octane）** 的单机与多机零停机部署及进程托管工具。

## 模块分层

```text
main.go                  # 根入口，调用 cmd.Execute()
cmd/                     # Cobra CLI 命令层（root.go 分组/全局参数与一命令一文件子命令）
  internal/config/       # 配置解析（YAML 强校验、go/rust/php 预设、rollout 编排、多机拓扑与按节点裁剪）
  internal/project/      # 本地项目封装（本地构建 build.command、单文件 .pkg 打包与元数据）
  internal/process/      # 宿主机版本目录、跨平台子进程与通用监管（解压/Git 镜像构建/软链/环境变量/崩溃自愈/RSS/cgroup）
  internal/rollout/      # 按进程类别拆分的发布策略（web L7 流式反代零停机 / worker 优雅停旧再拉新 / schedule）
  internal/daemon/       # 服务端守护进程协调层（rollout 流程执行、部署互斥锁、state.json、本地管理 API）
  internal/remote/       # 远程服务器操作（SSH/SCP 封装、systemd 渲染安装启停、单机/多机滚动发布）
```

## 核心特性

- **三套生态原生适配**：
  - **Laravel Go**：自动注入 `GOMEMLIMIT`（90% `memory_limit`）、`GOMAXPROCS` 与 `SERVER_SHUTDOWN_TIMEOUT`；
  - **Laravel Rust**：自动注入 `TOKIO_WORKER_THREADS` 与端口环境变量；
  - **Laravel PHP (FrankenPHP Octane)**：使用宿主机安装的 `frankenphp`，动态分配隔离 `{{port}}`，配合 `Caddyfile` 中的 `admin off` 配置，自动软链 `.env` 并按进程组统计总 RSS。
- **自定义声明式 `rollout` 编排**：
  - 默认按 `web` → `worker` → `schedule` 顺序切换；
  - 可在 `rollout:` 中编排 `run`（支持 `on: primary` 或 `on: all`）、`service` 与 `mode` 的执行顺序，`rollback` 仅执行服务切换步骤。
- **三类进程调度与发布策略**：
  - `web`：内置 L7 流式反代（`FlushInterval: -1`、`RWMutex` + `WaitGroup` 精确排空），探活 2xx 后原子切流、后台排空在途请求，支持 SSE 与长连接；
  - `worker`：托管队列多副本与后台常驻进程；发布时先优雅停止旧实例（配置 `restart_command` 时执行该命令等待任务完成退出，其余实例发送 `SIGTERM`），再并行启动新版本并校验 `min_ready`，实例退出时自动拉起；
  - `schedule`：按整分钟（`xx:xx:00`，等效 `* * * * * schedule:run`）触发定时任务，保护运行中任务引用的版本目录并在停机时等待任务收尾。
- **多机角色拓扑与声明式滚动顺序**：
  - `deploy/targets/<target>/laravel-deploy.yaml` 支持 `hosts` 列表为每台机器分配不同 `services` 与 `overrides`，严格按 `hosts` 声明顺序逐台滚动发布，并自动按节点身份裁剪远端配置与 `rollout` 步骤。

## 快速开始

1. 根据技术栈选择参考配置并放置于项目根目录 `laravel-deploy.yaml`：
   - Laravel Go：[examples/laravel-go/laravel-deploy.yaml](examples/laravel-go/laravel-deploy.yaml)
   - Laravel Rust：[examples/laravel-rust/laravel-deploy.yaml](examples/laravel-rust/laravel-deploy.yaml)
   - Laravel PHP (FrankenPHP Octane)：[examples/laravel-php-frankenphp/laravel-deploy.yaml](examples/laravel-php-frankenphp/laravel-deploy.yaml)
2. 在 `deploy/targets/prod/laravel-deploy.yaml` 填写单机或 `hosts` 多机拓扑信息（参考：[examples/multi-server/target.laravel-deploy.yaml](examples/multi-server/target.laravel-deploy.yaml)）。
3. 初始化远程服务器（创建目录、安装 `laravel-deploy`、按节点裁剪并启用 `systemd` unit；PHP 场景需预先在服务器安装好 `frankenphp` 与 `composer`）：

```shell
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o /tmp/laravel-deploy-linux .
laravel-deploy init -t prod --deploy-bin /tmp/laravel-deploy-linux
```

4. 执行零停机发布：

```shell
laravel-deploy deploy -t prod
```

## 常用命令

```shell
# 本地构建与单机托管
laravel-deploy pack [-c laravel-deploy.yaml] [-o app.pkg]
laravel-deploy serve [-c laravel-deploy.yaml]
laravel-deploy reload [-c laravel-deploy.yaml] [--package app.pkg] [--ref main]
laravel-deploy rollback [-c laravel-deploy.yaml] [--release <id>]
laravel-deploy status [-c laravel-deploy.yaml] [--json]
laravel-deploy exec [-c laravel-deploy.yaml] -- migrate --force
laravel-deploy install [-c laravel-deploy.yaml] [--user appuser]

# 远程单机 / 多机部署与节点点控
laravel-deploy init -t prod [--host web-1] [--deploy-bin /tmp/laravel-deploy-linux]
laravel-deploy deploy -t prod [--host web-2] [--package app.pkg] [--ref v1.2.3] [--skip-build]
laravel-deploy restart -t prod [--host web-1]
laravel-deploy status -t prod [--host worker-1] [--json]
laravel-deploy reload -t prod [--host web-1] [--ref main]
laravel-deploy rollback -t prod [--host web-1]
laravel-deploy logs -t prod [--host worker-1] -f -n 200
laravel-deploy exec -t prod [--host web-1] -- route:list
laravel-deploy run migrate -t prod [--host web-1]
laravel-deploy render -t prod
laravel-deploy completion zsh
```

## 平台支持

当前支持 Linux 生产部署与 macOS 本地开发，操作系统相关实现集中在 `internal/process/os_*.go`。`internal/process/os_windows.go` 提供 Windows 平台编译桩，支持跨平台编译检查（`CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build ./...`）。
