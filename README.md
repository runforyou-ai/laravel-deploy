# laravel-deploy

面向 **Laravel Go**、**Laravel Rust** 与 **Laravel PHP（FrankenPHP + Octane）** 的单机与多机零停机部署及进程托管工具。

## 模块分层

```text
cmd/laravel-deploy/      # 薄 CLI 入口（参数解析与分发）
  internal/config/       # 配置解析（YAML 强校验、go/rust/php 预设、rollout 编排、多机拓扑与按节点裁剪）
  internal/project/      # 本地项目封装（本地构建 build.command、单文件 .pkg 打包与元数据）
  internal/process/      # 宿主机版本目录、跨平台子进程与通用监管（解压/Git 镜像构建/软链/环境变量/崩溃自愈/RSS/cgroup）
  internal/rollout/      # 按进程类别拆分的零停机部署策略（web L7 流式反代 / worker 并行及 queue:restart / singleton / schedule）
  internal/daemon/       # 服务端守护进程协调层（rollout 流程执行、部署互斥锁、state.json、本地管理 API）
  internal/remote/       # 远程服务器操作（SSH/SCP 封装、systemd 渲染安装启停、单机/多机滚动发布）
```

## 核心特性

- **三套生态原生适配**：
  - **Laravel Go**：自动注入 `GOMEMLIMIT`（90% `memory_limit`）、`GOMAXPROCS` 与 `SERVER_SHUTDOWN_TIMEOUT`；
  - **Laravel Rust**：自动注入 `TOKIO_WORKER_THREADS` 与端口环境变量；
  - **Laravel PHP (FrankenPHP Octane)**：直接使用宿主机已安装的 `frankenphp`，自动分配独立 `{{port}}` 与 `{{admin_port}}`（同步 `CADDY_ADMIN`）、自动 `.env` 软链与进程组总 RSS 统计。
- **自定义声明式 `rollout` 编排**：
  - 未配置 `rollout` 时按 `web` → `worker` → `singleton` → `schedule` 默认切换；
  - 需要控制迁移或服务上线顺序时，可在 `rollout:` 中自由编排 `run`（支持 `on: primary` 或 `on: all`）、`service` 与 `mode` 步骤（`rollback` 自动跳过 `run` 步骤）。
- **四类进程零停机策略**：
  - `web`：内置 L7 流式反代（`FlushInterval: -1`、`RWMutex` + `WaitGroup` 精确排空），探活 2xx 后原子切流，完美支持 SSE 与长连接；
  - `worker`：多副本并行启动并同时完成 `min_ready` 校验；配置 `restart_command`（如 Laravel `queue:restart`）时发送优雅重启信号，旧进程跑完当前 Job 退出即以 0 退避补齐新版本（不翻倍峰值内存），且正常 exit 0 回收自动拉起；
  - `singleton`：独占常驻进程（如机器人长连接、独占锁/端口守护），支持严格先停后起或立即切新；
  - `schedule`：极简整分钟（`xx:xx:00`，等效 `* * * * * schedule:run`）触发器，互斥与异常留给 Laravel 框架自身处理，仅保障版本目录不提前清理与停机优雅收尾。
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
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o /tmp/laravel-deploy-linux github.com/runforyou-ai/laravel-deploy/cmd/laravel-deploy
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
laravel-deploy install [-c laravel-deploy.yaml] [--user omi]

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
laravel-deploy render -t prod --systemd
```

## 跨平台与 Windows Server 扩展架构

第一版完整支持 Linux（生产）与 macOS（本地开发测试），全部操作系统相关实现均收口在 `internal/process/` 包中（`os_*.go`）。`internal/process/os_windows.go` 保留完整编译签名占位，`CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build ./...` 可直接通过，后续接入 Windows Server 时仅需在该文件补齐 Job Object、Console Ctrl 优雅停机信号、进程组 RSS 与 Windows Service 适配即可。
