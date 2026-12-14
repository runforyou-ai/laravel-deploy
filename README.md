# laravel-deploy - 面向 Laravel Go 的 systemd 沙箱与零停机部署工具

## 设计理念

`laravel-deploy` 专为 **Laravel Go** 静态单二进制应用设计，遵循**仅前向发布（Roll-forward Only）**与**最小权限隔离**原则，将进程托管、资源配额、定时调度与日志采集全部交给原生 Ubuntu `systemd`，自身仅保留极薄的零停机反向代理与 Unix Domain Socket 控制面：

- **控制面与业务面双用户隔离**：每个应用自动创建独立的业务用户 `<app>` 与控制面用户 `<app>-ctl`；业务进程只能访问只读版本目录和显式声明的 `storage/`，完全看不到控制面 Socket、生产 `.env` 原文件及其他系统路径。
- **无 Shell 只读 Distroless 沙箱**：业务实例由 `root` 静态写死的 systemd 模板 unit 托管，默认开启 `TemporaryFileSystem=/:ro`、`NoExecPaths=`、`MemoryDenyWriteExecute=yes`、`ProtectControlGroups=yes`、`CapabilityBoundingSet=`、`NoNewPrivileges=yes` 与 `@system-service` seccomp 过滤，沙箱内不存在 `/bin/sh` 且可写目录禁止执行。
- **日常发布零 `sudo`、零 `scp`、零 `/tmp`**：仅首次 `init` 需要特权创建双用户、安装静态 unit 与最小 polkit 授权；日常 `deploy`、`status`、`logs`、`exec`、`env push/pull` 全部通过 SSH 管道直连 `/run/laravel-deploy-<app>/control.sock` 或 `journalctl`，全程免 `sudo`。
- **服务端无冗余状态文件**：服务端不再保留 `config.yaml`、`admin.json`、`state.json` 或常驻 `.pkg` 压缩包，仅留运行期 Unix Socket、`links/current` 原子软链与当前不可变版本目录（含 `app` 与 `public/`）。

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

目标配置 `deploy/targets/prod/laravel-deploy.yaml`（单机直接填写 `host`，需要经由跳板机时可选填 `proxy_jump`）：

```yaml
host: ecs-user@10.0.0.11
proxy_jump: ecs-user@203.0.113.10
```

体检、初始化与零停机发布：

```shell
laravel-deploy doctor
laravel-deploy init       # 仅首次或修改服务资源/拓扑时运行（需要免密 sudo）
laravel-deploy deploy     # 日常流式零停机发布（免 sudo、免 scp、无 /tmp）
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
├── storage/                             # 0750 <app>:<app>（业务沙箱唯一可写且 NoExec）
└── public -> /var/lib/laravel-deploy/<app>/links/current/public

/var/lib/laravel-deploy/<app>/           # 0750 <app>-ctl:<app>
├── releases/<active>/                   # 只读不可变版本目录（app 0750 + public/ 0640）
├── links/                               # current 及各实例版本软链
├── specs/                               # exec 沙箱命令临时参数
└── env/                                 # 0700 <app>-ctl:<app>-ctl（业务沙箱完全不可见）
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
