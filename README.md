# laravel-deploy - 面向 Laravel 的轻量级零停机部署与进程托管工具


## 它解决什么问题

`laravel-deploy` 是一个单二进制部署与进程托管工具，将零停机发布能力与 Ubuntu `systemd` 结合，覆盖 **Laravel Go**、**Laravel Rust** 与 **Laravel PHP（FrankenPHP + Octane）** 应用。

每台目标 Ubuntu 机器上由 `systemd` 托管一个 `laravel-deploy serve` 守护进程，对外监听固定端口对接上游负载均衡或反向代理，对内托管 `web`、`worker`、`schedule` 子进程。应用根目录（默认 `/var/www/<app>`）保持标准 Laravel 目录形态，仅存放 `.env`、`storage/` 与指向当前活跃版本 `public/` 的原子软链；版本目录与运行状态单独存放在 `/var/lib/laravel-deploy/<app>`。

开发与发布侧通过本机（macOS Apple Silicon）单一 `laravel-deploy` CLI 完成完整工作流：一行安装、交互式初始化配置、环境体检、SSH 分发打包、健康检查、原子流量切换、自动清理已排空旧版本、多机滚动发布与远程运维。


## 快速上手

在本机执行一行命令安装最新版 `laravel-deploy`（自动校验 SHA256 并安装到 `/usr/local/bin` 或 `~/.local/bin`）：

```shell
curl -fsSL https://raw.githubusercontent.com/runforyou-ai/laravel-deploy/main/install.sh | sh
```

进入 Laravel 项目根目录运行向导命令。`setup` 自动识别 `go.mod`、`Cargo.toml`、`composer.json`、`package.json`、迁移目录与 Git 仓库信息，并通过交互表单生成 `laravel-deploy.yaml` 与 `deploy/targets/prod/laravel-deploy.yaml`（传入 `-y` 按探测默认值直接落盘）：

```shell
laravel-deploy setup
```

生成后的 `laravel-deploy.yaml` 示例结构：

```yaml
app: my-app
runtime: go
default_target: prod
source: package
shared_dirs:
  - storage

build:
  os: linux
  arch: amd64
  binary: app
  include:
    - public
  command: |
    npm ci && npm run build
    CGO_ENABLED=0 GOOS="$LARAVEL_DEPLOY_OS" GOARCH="$LARAVEL_DEPLOY_ARCH" go build -o "$LARAVEL_DEPLOY_OUT/app" .
    cp -R public/. "$LARAVEL_DEPLOY_OUT/public/"

services:
  web:
    mode: web
    command: ["serve"]
    listen: 127.0.0.1:8080
    health_path: /up

  queue-high:
    mode: worker
    command: ["queue:work", "--queue=high"]
    restart_command: ["queue:restart"]

  schedule:
    mode: schedule
    command: ["schedule:run"]
```

对应的 `deploy/targets/prod/laravel-deploy.yaml` 目标文件：

```yaml
host: deploy@10.0.0.11
remote_dir: /var/www/my-app
service_user: appuser
use_sudo: true
deploy_bin: /usr/local/bin/laravel-deploy
env_file: .env
```

推送生产环境 `.env` 并体检本机工具链与目标 Ubuntu 服务器前提：

```shell
laravel-deploy env push
laravel-deploy doctor
```

执行发布命令完成首次初始化与零停机上线：

```shell
laravel-deploy deploy
```

当目标目录仅有一套环境或在配置中设置了 `default_target` 时，`deploy`、`status`、`logs`、`exec` 等命令自动命中默认目标，多环境场景使用 `-t <target>` 切换目标。

发布全新 Ubuntu 节点时，守护进程会先自动创建 `service_user`、应用根目录 `/var/www/<app>` 与运行态目录 `/var/lib/laravel-deploy/<app>`，探测远端 `amd64`/`arm64` 架构并从本机缓存分发同版本 `laravel-deploy` 二进制、同步配置并启用 `systemd` unit，随后无缝进入首次上线流程。

在发布构建与切换阶段，`laravel-deploy` 在本地完成构建打包为单文件 `.pkg` 并上传（`source: git` 模式则在远端隔离版本目录拉取分支与构建），自动将应用目录中的持久化目录挂载到新版本目录；随后在临时回环端口拉起新版本 `web` 并探活，收到 `2xx` 后将全部新流量与应用目录中的 `public` 软链原子切换至新版本。

切换完成后，守护进程在后台等待旧版本排空全部在途请求后优雅停止旧实例，并立即删除已排空的旧版本目录，保持运行态目录整洁。若新版本启动失败或健康检查超时，本次发布立即中止并返回非零退出码，线上流量继续由当前健康版本承接。

运行 `laravel-deploy help` 或 `laravel-deploy help <command>` 可查看完整选项；传入 `-v` 或 `--verbose` 可输出完整底层调试日志。

### 目录分层与磁盘清理

服务器端明确区分应用根目录与内部运行态目录：

```text
/var/www/my-app/                 # 应用根目录（remote_dir，默认 /var/www/<app>）
├── .env                         # 生产环境变量（0600）
├── storage/                     # 持久化共享目录（shared_dirs）
└── public -> /var/lib/laravel-deploy/my-app/releases/<active>/public

/var/lib/laravel-deploy/my-app/  # 运行态目录（state_dir，默认 /var/lib/laravel-deploy/<app>）
├── config.yaml                  # 同步后的服务编排配置
├── app.pkg                      # 当前版本包（供服务器重启后自恢复）
├── state.json / admin.json      # 守护进程活跃状态与本地管理端点
└── releases/<active>/           # 当前活跃版本二进制与资产
```

每次切换成功且旧实例完成请求排空与任务收尾后，守护进程立即自动删除旧版本目录，仅保留当前活跃版本以及正在执行中的任务所引用的目录。

### 自定义健康检查与流式响应

对于 `mode: web` 服务，`laravel-deploy` 默认每 `200ms` 向 `/up` 发送一次 `GET` 请求，返回 `2xx` 状态码视为健康，默认探测超时为 `30s`，优雅排空等待超时为 `30s`。

内置代理默认启用流式响应刷出（`streaming: true`），支持 SSE 与实时流式输出。在版本切流瞬间遇到旧连接刚关闭引发的建连失败时，反代会自动重试并切换至当前活跃后端。可通过服务字段按需调整探测与超时策略：

```yaml
services:
  web:
    mode: web
    command: ["serve"]
    listen: 127.0.0.1:8080
    health_path: /healthz
    health_timeout: 45s
    health_interval: 250ms
    shutdown_timeout: 120s
    streaming: true
```

### Worker 多副本与优雅退场

`mode: worker` 用于托管队列消费进程与独立后台常驻进程，支持通过 `replicas` 配置并行运行的副本数量。

切换版本时，守护进程会先优雅停止旧版本实例：配置了 `restart_command`（例如 `["queue:restart"]`）时执行该命令等待任务收尾退出，未配置时向旧进程组发送 `SIGTERM`。旧实例完全退出后，守护进程并行拉起全部新版本副本，并等待 `min_ready`（默认 `2s`）确认进程稳定存活。运行期间如有副本意外退出，托管进程会以带抖动的指数退避策略自动重新拉起。

```yaml
services:
  queue-default:
    mode: worker
    command: ["php-cli", "artisan", "queue:work", "--queue=default", "--tries=3", "--max-time=3600"]
    restart_command: ["php-cli", "artisan", "queue:restart"]
    replicas: 5
    min_ready: 2s
    shutdown_timeout: 120s

  tg-bot:
    mode: worker
    command: ["php-cli", "artisan", "bot:run"]
    replicas: 1
    shutdown_timeout: 30s
```

### 整分钟调度任务

`mode: schedule` 会在每分钟 `xx:xx:00` 触发一次指定命令（例如 `["schedule:run"]`），等效于标准的分钟级 Laravel 调度入口。调度任务运行期间会持有对应版本目录的引用计数以保护正在执行的版本，停机或切换版本时会等待当前任务执行完成，默认 `shutdown_timeout` 为 `5m`。

```yaml
services:
  schedule:
    mode: schedule
    command: ["schedule:run"]
    shutdown_timeout: 5m
    nice: 10
```

### 自定义发布编排

当未配置 `rollout` 时，发布按 `web` → `worker` → `schedule` 的默认顺序切换全部服务。通过在配置中声明 `rollout` 列表，可以显式编排命令步骤（`run`）、单个服务（`service`）以及整类模式（`mode`）的执行顺序。

其中 `run` 步骤支持通过 `on` 指定执行节点范围：`on: primary`（默认值）仅在多机拓扑的主节点运行，适合执行数据库迁移；`on: all` 在目标下的全部节点运行。

```yaml
rollout:
  - run: ["migrate", "--force"]
    on: primary
  - mode: web
  - service: queue-high
  - mode: schedule
```

### 运行时适配（Go、Rust 与 PHP）

`laravel-deploy` 为三种 Laravel 生态提供运行时环境变量与构建生命周期预设：

- **Laravel Go**（`runtime: go`，`source: package`）：根据 `memory_limit`、`cpu_cores` 与 `shutdown_timeout` 自动向子进程注入 `GOMEMLIMIT`（内存上限的 90%）、`GOMAXPROCS` 与 `SERVER_SHUTDOWN_TIMEOUT`。
- **Laravel Rust**（`runtime: rust`，`source: package`）：根据 `cpu_cores` 自动注入 `TOKIO_WORKER_THREADS`，并按 `port_env` / `host_env` 注入动态分配的回环地址与端口。
- **Laravel PHP（FrankenPHP + Octane）**（`runtime: php`，`source: git`）：使用宿主机预装的 `frankenphp` 与 `composer`；每次发布在隔离版本目录拉取仓库并执行 `git.build_commands`，默认在版本目录下创建指向 `env_file` 的 `.env` 软链，并通过命令模板中的 `{{host}}`、`{{port}}` 占位符注入隔离监听地址（在 `Caddyfile` 全局块中配置 `admin off` 关闭管理端口）。

```yaml
app: shop
runtime: php
default_target: prod
source: git
executable: /usr/local/bin/frankenphp
shared_dirs:
  - storage
symlink_env: true

git:
  url: git@github.com:acme/shop.git
  branch: main
  build_commands:
    - composer install --no-dev --optimize-autoloader --no-interaction
    - /usr/local/bin/frankenphp php-cli artisan config:cache

services:
  web:
    mode: web
    command: ["php-cli", "artisan", "octane:frankenphp", "--host={{host}}", "--port={{port}}", "--caddyfile=./Caddyfile"]
    listen: 127.0.0.1:8080
```

### 多服务器拓扑与滚动发布

在 `deploy/targets/<target>/laravel-deploy.yaml` 中使用 `hosts` 列表可以声明多台服务器及其承担的服务角色：

```yaml
remote_dir: /var/www/my-app
service_user: appuser
use_sudo: true
deploy_bin: /usr/local/bin/laravel-deploy
env_file: .env

hosts:
  - name: web-1
    host: deploy@10.0.0.11
    services: [web]
    primary: true
    overrides:
      web:
        listen: 0.0.0.0:8080

  - name: web-2
    host: deploy@10.0.0.12
    services: [web]
    overrides:
      web:
        listen: 0.0.0.0:8080
        replicas: 2
        cpu_cores: 4

  - name: worker-1
    host: deploy@10.0.0.13
    services: [queue-high, schedule]
```

执行 `deploy` 时，`laravel-deploy` 严格按照 `hosts` 声明的顺序逐台滚动推进，并自动按节点分配的 `services` 裁剪发送到各机器的配置内容与 `rollout` 步骤。借助 `--host <name>` 参数可以对单个指定节点独立执行发布、状态查询或日志跟踪。

### 同一项目部署多套实例

同一份代码需要以不同域名、配置与数据库对外提供多套独立实例时，可在 `deploy/targets/` 下分别创建对应目标（例如 `site-a` 与 `site-b`）并各自维护 `.env`：

```yaml
# deploy/targets/site-a/laravel-deploy.yaml
app: my-app-site-a
host: deploy@10.0.0.11
remote_dir: /var/www/my-app-site-a
service_user: my-app-site-a
use_sudo: true
env_file: .env
overrides:
  web:
    listen: 127.0.0.1:8081
```

```yaml
# deploy/targets/site-b/laravel-deploy.yaml
app: my-app-site-b
host: deploy@10.0.0.11
remote_dir: /var/www/my-app-site-b
service_user: my-app-site-b
use_sudo: true
env_file: .env
overrides:
  web:
    listen: 127.0.0.1:8082
```

当多套实例部署在同一台 Ubuntu 主机时，通过目标文件内的 `app` 覆盖各自的 `systemd` unit 名称及 `/var/lib/laravel-deploy/<app>` 状态目录，并配置独立的 `remote_dir`、`service_user` 与 `overrides.web.listen`，即可由上游反向代理按域名分流到各自监听端口；在 `source: git` 模式下也可设置 `git_branch` 为不同实例指定默认跟踪分支。

发布与日常运维按目标名隔离操作，同时支持逗号列表或 `--all` 顺次发布多套实例（`source: package` 模式下本机仅构建打包一次并复用到全部目标）：

```shell
laravel-deploy deploy -t site-a
laravel-deploy deploy -t site-a,site-b
laravel-deploy deploy --all
```

### 资源限制、内存自愈与 systemd 集成

在 Ubuntu 宿主机上，`laravel-deploy` 直接写入 `cgroup v2` 子组为不同服务实施硬性资源隔离：`memory_limit` 写入 `memory.max`，`cpu_cores` 换算为 `cpu.max` 配额。同时支持按服务配置 `nice` 调度优先级与 `oom_score_adj`（守护进程保持 `OOMScoreAdjust=-500`，子进程默认 `0`）。

守护进程按 `memory_check_interval`（默认 `10s`）统计各个服务进程组（包含 FrankenPHP 多进程等子进程树）的 RSS 总占用。当连续两次采样超过 `max_memory_restart` 软阈值时，触发自动零停机自轮转释放内存。

在进程树层面，由 `init` 或首次 `deploy` 生成的 `systemd` unit 默认开启 `Type=notify` 启动上报、`WatchdogSec=30s` 看门狗保活与 `Delegate=yes` cgroup 委派权限，子进程输出同时通过滚动日志文件进行切分与 gzip 归档。


## 日常运维命令

远程部署、体检与节点点控（单目标或已配置 `default_target` 时可省略 `-t`，多节点可通过 `--host <name>` 筛选）：

```shell
laravel-deploy setup [-y] [--force]
laravel-deploy doctor [-t prod] [--host web-1] [--json]
laravel-deploy env push [-t prod] [--host web-1] [-f .env.prod]
laravel-deploy env pull [-t prod] [--host web-1] [-o -]
laravel-deploy deploy [-t prod | -t site-a,site-b | --all] [--host web-2] [--package app.pkg] [--ref v1.2.3] [--skip-build]
laravel-deploy init [-t prod] [--upgrade-deploy]
laravel-deploy status [-t prod] [--host web-1] [--json]
laravel-deploy logs [-t prod] [--host worker-1] -f -n 200
laravel-deploy exec [-t prod] [--host web-1] -- route:list
laravel-deploy run migrate [-t prod] [--host web-1]
laravel-deploy reload [-t prod] [--host web-1] [--ref main]
laravel-deploy restart [-t prod] [--host web-1]
```

本机自升级、打包、单机托管与辅助工具：

```shell
laravel-deploy upgrade [--version v0.4.0] [--force]
laravel-deploy pack [-c laravel-deploy.yaml] [-o app.pkg]
laravel-deploy serve [-c laravel-deploy.yaml]
laravel-deploy render [-t prod]
laravel-deploy install [-c laravel-deploy.yaml] [--user appuser]
laravel-deploy completion zsh
```


## 构建与安装

在 macOS（Apple Silicon）或 Ubuntu 通过安装脚本一键安装并校验 SHA256：

```shell
curl -fsSL https://raw.githubusercontent.com/runforyou-ai/laravel-deploy/main/install.sh | sh
```

日常版本升级直接执行：

```shell
laravel-deploy upgrade
```

从源码构建或交叉编译：

```shell
go build -o laravel-deploy .
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o laravel-deploy-linux-amd64 .
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o laravel-deploy-linux-arm64 .
go install github.com/runforyou-ai/laravel-deploy@latest
```

平台支持涵盖 Ubuntu 生产部署与 macOS 本地开发，操作系统差异实现集中于 `internal/process/os_*.go`，其中 `internal/process/os_windows.go` 提供 Windows 平台编译桩以支持跨平台编译检查（`CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build ./...`）。


## 参考示例

完整的单机与多服务器配置示例位于 [examples](./examples) 目录：

- [examples/laravel-go](examples/laravel-go) — Laravel Go 单机配置与目标服务器配置
- [examples/laravel-rust](examples/laravel-rust) — Laravel Rust 单机配置与目标服务器配置
- [examples/laravel-php-frankenphp](examples/laravel-php-frankenphp) — Laravel PHP（FrankenPHP + Octane）Git 构建与多副本配置
- [examples/multi-server](examples/multi-server) — 多服务器角色拓扑与按节点覆写配置
- [examples/multi-instance](examples/multi-instance) — 同项目同机部署多套独立实例配置示例
