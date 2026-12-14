# laravel-deploy - 面向 Laravel Go 的 systemd 沙箱与零停机部署工具

## 设计理念

`laravel-deploy` 专为 **Laravel Go** 静态单二进制应用设计，采用前向发布（Roll-forward Only）与最小权限隔离模型，将进程托管、资源配额、定时调度与日志采集交由原生 Ubuntu `systemd` 完成，自身提供极薄的零停机反向代理与 Unix Domain Socket 控制面：

- **控制面与业务面双用户隔离**：每个应用自动创建独立的业务用户 `<app>` 与控制面用户 `<app>-ctl`；业务进程以 `<app>` 身份运行，文件系统视图限定在只读版本目录与 `shared_dirs` 声明的持久化目录（默认 `storage/`）；控制面 Socket 与生产 `.env` 仅对 `<app>-ctl` 开放。
- **只读 Distroless 沙箱**：业务实例由 `root` 静态安装的 systemd 模板 unit 托管，以 `TemporaryFileSystem=/:ro` 挂载空只读根文件系统，仅绑定只读版本目录、TLS/DNS/时区数据及 `shared_dirs` 可写持久化目录（配合 `NoExecPaths` 限制为纯数据读写），并启用 `MemoryDenyWriteExecute=yes`、`ProtectControlGroups=yes`、`CapabilityBoundingSet=`、`NoNewPrivileges=yes` 与 `@system-service` seccomp 过滤。
- **SSH 管道直连控制面**：首次 `init` 使用特权创建双用户、安装静态 unit 与最小 polkit 授权；日常 `deploy`、`status`、`logs`、`exec`、`env push/pull` 均由普通部署账号通过 SSH 标准输入/输出管道直连 `/run/laravel-deploy-<app>/control.sock` 或 `journalctl` 执行。
- **极简服务端运行态**：服务端运行态仅保留 `/run/laravel-deploy-<app>/control.sock` Unix Socket、`links/current` 原子软链、生产 `env/app.env` 与当前活跃的不可变版本目录（含 `app` 与 `public/`）。

## 快速上手

安装最新版 CLI：

```shell
curl -fsSL https://raw.githubusercontent.com/runforyou-ai/laravel-deploy/main/install.sh | sh
```

在 Laravel Go 项目根目录运行配置向导：

```shell
laravel-deploy setup
```

生成后的 `laravel-deploy.yaml` 示例：

```yaml
app: omi-router
default_target: prod
migrate: true
shared_dirs:
  - storage

build:
  arch: amd64

services:
  web:
    mode: web
    listen: 127.0.0.1:8080
    replicas: 1
    health_path: /up
    streaming: true
    shutdown_timeout: 120s
    memory_limit: 512MiB
    cpu_cores: 1.5

  schedule:
    mode: schedule
    shutdown_timeout: 5m
    nice: 10
```

目标配置 `deploy/targets/prod/laravel-deploy.yaml`（单机直接填写 `host`，经由跳板机连接时按需填写 `proxy_jump`）：

```yaml
host: ecs-user@10.0.0.11
proxy_jump: ecs-user@203.0.113.10
```

体检、初始化与零停机发布：

```shell
laravel-deploy doctor
laravel-deploy init       # 首次或修改服务资源/拓扑时运行（使用免密 sudo）
laravel-deploy deploy     # 通过 SSH 管道流式推送并零停机热切换
```

## 多服务器拓扑与同机多实例

多机部署在目标配置中使用 `hosts` 列表，按节点各自配置 `host` 与可选 `proxy_jump`，发布按声明顺序滚动推进，仅 `primary: true` 节点执行数据库迁移：

```yaml
hosts:
  - name: web-1
    host: deploy@10.0.0.11
    proxy_jump: jump@203.0.113.10
    services: [web]
    primary: true

  - name: worker-1
    host: deploy@10.0.0.12
    services: [queue-default, schedule]
```

同一份代码在同一台机器部署多套独立实例时，在各目标文件中覆盖 `app` 与 `overrides.web.listen` 即可自动隔离用户、目录、Socket 与 systemd unit，并支持 `-t site-a,site-b` 或 `--all` 一次编译多目标顺次发布。

## 服务端目录布局

```text
/run/laravel-deploy-<app>/control.sock   # 控制面 Unix Socket（0660 <app>-ctl，停机自动清理）

/var/www/<app>/
├── storage/                             # 0750 <app>:<app>（shared_dirs 声明的可写持久化目录，挂载为 NoExec）
└── public -> /var/lib/laravel-deploy/<app>/links/current/public

/var/lib/laravel-deploy/<app>/           # 2750 <app>-ctl:<app>（含 setgid 继承业务只读组）
├── releases/<active>/                   # 只读不可变版本目录（app 0750 + public/ 0640）
├── links/                               # current 及各实例版本软链
├── specs/                               # exec 沙箱命令临时参数
└── env/                                 # 0700 <app>-ctl:<app>-ctl（仅控制面用户与 root 可访问）
    └── app.env                          # 0600 生产环境变量，由 systemd 以 root 注入内存
```

## 日常运维命令

```shell
laravel-deploy setup [-y] [--force] [--host ...] [--proxy-jump ...]
laravel-deploy doctor [-t prod] [--host web-1] [--json]
laravel-deploy init [-t prod] [--host web-1] [--upgrade-deploy]
laravel-deploy deploy [-t prod | -t site-a,site-b | --all] [--host web-1] [--skip-build]
laravel-deploy status [-t prod] [--host web-1] [--json]
laravel-deploy logs [-t prod] [--host web-1] [-f] [-n 200]
laravel-deploy exec [-t prod] [--host web-1] -- route:list
laravel-deploy env push [-t prod] [--host web-1] [-f .env.prod]
laravel-deploy env pull [-t prod] [--host web-1] [-o -]
laravel-deploy render [-t prod]
laravel-deploy upgrade [--version v1.0.0] [--force]
```

## 参考示例

- [examples/laravel-go](examples/laravel-go) — 单机部署示例
- [examples/multi-server](examples/multi-server) — 多服务器角色拓扑示例
- [examples/multi-instance](examples/multi-instance) — 同机多套独立实例示例
