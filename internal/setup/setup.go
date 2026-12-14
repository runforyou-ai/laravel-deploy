package setup

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/charmbracelet/huh"
	"github.com/runforyou-ai/laravel-deploy/internal/config"
)

var nonAppNameChars = regexp.MustCompile(`[^a-z0-9_-]+`)

// DetectedProject 保存从项目根目录自动嗅探到的技术栈与构建特征。
type DetectedProject struct {
	Dir           string
	AppName       string
	Runtime       string
	LaravelGo     bool
	HasFrontend   bool
	HasMigrations bool
	PackageName   string
	GitURL        string
	GitBranch     string
}

// Options 定义 setup 初始化生成的完整参数集合。
type Options struct {
	Dir         string
	App         string
	Runtime     string
	Services    []string
	WithMigrate bool
	HasFrontend bool
	BinaryName  string
	GitURL      string
	GitBranch   string

	Target      string
	SSHHost     string
	ProxyJump   string
	Arch        string
	RemoteDir   string
	ServiceUser string
	Force       bool
}

// Result 记录 setup 落盘写入的文件路径。
type Result struct {
	ProjectConfigPath string
	TargetConfigPath  string
	UpdatedGitignore  bool
}

// DetectProject 扫描项目目录，自动识别 Go / Rust / PHP 运行时及前端、迁移与 Git 信息。
func DetectProject(dir string) DetectedProject {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		absDir = dir
	}

	d := DetectedProject{
		Dir:       absDir,
		AppName:   normalizeAppName(filepath.Base(absDir)),
		Runtime:   config.RuntimeGo,
		GitBranch: "main",
	}

	if data, err := os.ReadFile(filepath.Join(absDir, "go.mod")); err == nil {
		d.Runtime = config.RuntimeGo
		d.LaravelGo = strings.Contains(string(data), "go.laravel.com")
	} else if data, err := os.ReadFile(filepath.Join(absDir, "Cargo.toml")); err == nil {
		d.Runtime = config.RuntimeRust
		d.PackageName = parseCargoPackageName(string(data))
	} else if fileExists(filepath.Join(absDir, "composer.json")) && fileExists(filepath.Join(absDir, "artisan")) {
		d.Runtime = config.RuntimePHP
	}

	d.HasFrontend = fileExists(filepath.Join(absDir, "package.json"))
	d.HasMigrations = dirExists(filepath.Join(absDir, "database", "migrations")) || dirExists(filepath.Join(absDir, "migrations"))

	if url := readGitOutput(absDir, "config", "--get", "remote.origin.url"); url != "" {
		d.GitURL = url
	}
	if branch := readGitOutput(absDir, "symbolic-ref", "--short", "HEAD"); branch != "" {
		d.GitBranch = branch
	}
	return d
}

// DefaultOptions 根据自动探测结果组装可直接落盘的默认配置参数。
func DefaultOptions(d DetectedProject) Options {
	appName := normalizeAppName(d.AppName)
	binName := "app"
	if d.Runtime == config.RuntimeRust && d.PackageName != "" {
		binName = d.PackageName
	}
	return Options{
		Dir:         d.Dir,
		App:         appName,
		Runtime:     d.Runtime,
		Services:    []string{config.ModeWeb, config.ModeWorker, config.ModeSchedule},
		WithMigrate: d.HasMigrations || d.LaravelGo || d.Runtime == config.RuntimePHP,
		HasFrontend: d.HasFrontend,
		BinaryName:  binName,
		GitURL:      d.GitURL,
		GitBranch:   d.GitBranch,
		Target:      "prod",
		SSHHost:     "ubuntu@127.0.0.1",
		Arch:        "amd64",
		RemoteDir:   "/var/www/" + appName,
		ServiceUser: appName,
	}
}

// PromptInteractive 通过终端交互表单向导确认项目与 Ubuntu 服务器部署参数。
func PromptInteractive(d DetectedProject, opts Options) (Options, error) {
	theme := huh.ThemeCharm()
	initialApp := opts.App

	step1 := huh.NewForm(
		huh.NewGroup(
			huh.NewInput().
				Title("应用名称").
				Description("仅允许小写字母、数字、短横线与下划线").
				Value(&opts.App).
				Validate(func(v string) error {
					if normalizeAppName(v) != v || v == "" {
						return errors.New("名称仅支持小写字母、数字、- 和 _，且以字母或数字开头")
					}
					return nil
				}),
			huh.NewSelect[string]().
				Title("Laravel 运行时生态").
				Options(
					huh.NewOption("Laravel Go (单文件打包零停机)", config.RuntimeGo),
					huh.NewOption("Laravel Rust (单文件打包零停机)", config.RuntimeRust),
					huh.NewOption("Laravel PHP (FrankenPHP + Octane + Git 构建)", config.RuntimePHP),
				).
				Value(&opts.Runtime),
			huh.NewMultiSelect[string]().
				Title("需要托管的服务进程").
				Options(
					huh.NewOption("Web HTTP 服务 (web)", config.ModeWeb),
					huh.NewOption("队列消费与后台常驻 (worker)", config.ModeWorker),
					huh.NewOption("整分钟定时调度 (schedule)", config.ModeSchedule),
				).
				Value(&opts.Services).
				Validate(func(v []string) error {
					if len(v) == 0 {
						return errors.New("至少选择一个服务进程")
					}
					return nil
				}),
			huh.NewConfirm().
				Title("发布时自动执行数据库迁移？").
				Affirmative("是").
				Negative("否").
				Value(&opts.WithMigrate),
		),
	).WithTheme(theme)

	if err := step1.Run(); err != nil {
		return Options{}, err
	}

	if opts.RemoteDir == "" || opts.RemoteDir == "/var/www/"+initialApp {
		opts.RemoteDir = "/var/www/" + opts.App
	}
	if opts.ServiceUser == "" || opts.ServiceUser == initialApp {
		opts.ServiceUser = opts.App
	}
	if opts.Runtime == config.RuntimeRust && (opts.BinaryName == "" || opts.BinaryName == "app") && d.PackageName != "" {
		opts.BinaryName = d.PackageName
	}

	if opts.Runtime == config.RuntimePHP {
		phpForm := huh.NewForm(
			huh.NewGroup(
				huh.NewInput().
					Title("Git 仓库地址").
					Description("目标 Ubuntu 服务器将从该地址拉取代码并在隔离目录构建").
					Value(&opts.GitURL).
					Validate(func(v string) error {
						if strings.TrimSpace(v) == "" {
							return errors.New("PHP 模式要求填写 git.url")
						}
						return nil
					}),
				huh.NewInput().
					Title("默认部署分支").
					Value(&opts.GitBranch),
			),
		).WithTheme(theme)
		if err := phpForm.Run(); err != nil {
			return Options{}, err
		}
	}

	step2 := huh.NewForm(
		huh.NewGroup(
			huh.NewInput().
				Title("部署目标环境名").
				Value(&opts.Target).
				Validate(func(v string) error {
					if strings.TrimSpace(v) == "" {
						return errors.New("部署目标名称不能为空")
					}
					return nil
				}),
			huh.NewInput().
				Title("Ubuntu SSH 地址").
				Description("格式例如 deploy@1.2.3.4 或 SSH Config 别名").
				Value(&opts.SSHHost).
				Validate(func(v string) error {
					if strings.TrimSpace(v) == "" {
						return errors.New("SSH 地址不能为空")
					}
					return nil
				}),
			huh.NewInput().
				Title("SSH 跳板机（可选）").
				Description("经由跳板机连接时填写（如 jump@1.2.3.4 或 jump1,jump2），留空则直连").
				Value(&opts.ProxyJump).
				Validate(func(v string) error {
					if strings.ContainsAny(strings.TrimSpace(v), " \t\r\n") {
						return errors.New("跳板机地址不能包含空白字符")
					}
					return nil
				}),
			huh.NewSelect[string]().
				Title("Ubuntu 目标机 CPU 架构").
				Options(
					huh.NewOption("amd64 (x86_64)", "amd64"),
					huh.NewOption("arm64 (aarch64)", "arm64"),
				).
				Value(&opts.Arch),
			huh.NewInput().
				Title("远端应用部署根目录").
				Value(&opts.RemoteDir),
			huh.NewInput().
				Title("守护进程系统运行用户").
				Description("首次初始化会在 Ubuntu 自动创建该系统用户").
				Value(&opts.ServiceUser),
		),
	).WithTheme(theme)

	if err := step2.Run(); err != nil {
		return Options{}, err
	}
	return opts, nil
}

// RenderProjectYAML 生成根目录 laravel-deploy.yaml 内容。
func RenderProjectYAML(opts Options) []byte {
	hasWeb := slices.Contains(opts.Services, config.ModeWeb)
	hasWorker := slices.Contains(opts.Services, config.ModeWorker)
	hasSchedule := slices.Contains(opts.Services, config.ModeSchedule)

	var b strings.Builder
	fmt.Fprintf(&b, "app: %s\n", opts.App)
	fmt.Fprintf(&b, "runtime: %s\n", opts.Runtime)
	fmt.Fprintf(&b, "default_target: %s\n", opts.Target)

	switch opts.Runtime {
	case config.RuntimePHP:
		b.WriteString("source: git\n")
		b.WriteString("executable: /usr/local/bin/frankenphp\n")
		b.WriteString("shared_dirs:\n  - storage\n")
		b.WriteString("symlink_env: true\n")
	default:
		b.WriteString("source: package\n")
		b.WriteString("shared_dirs:\n  - storage\n")
	}
	b.WriteString("max_draining: 3\nmemory_check_interval: 10s\n")

	if opts.Runtime == config.RuntimePHP {
		gitURL := strings.TrimSpace(opts.GitURL)
		if gitURL == "" {
			gitURL = fmt.Sprintf("git@github.com:your-org/%s.git", opts.App)
		}
		branch := strings.TrimSpace(opts.GitBranch)
		if branch == "" {
			branch = "main"
		}
		fmt.Fprintf(&b, "\ngit:\n  url: %s\n  branch: %s\n  build_commands:\n", gitURL, branch)
		b.WriteString("    - composer install --no-dev --optimize-autoloader --no-interaction\n")
		if opts.HasFrontend {
			b.WriteString("    - npm ci && npm run build\n")
		}
		b.WriteString("    - /usr/local/bin/frankenphp php-cli artisan config:cache\n")
		b.WriteString("    - /usr/local/bin/frankenphp php-cli artisan route:cache\n")
		b.WriteString("    - /usr/local/bin/frankenphp php-cli artisan view:cache\n")
	} else {
		arch := opts.Arch
		if arch == "" {
			arch = "amd64"
		}
		bin := opts.BinaryName
		if bin == "" {
			bin = "app"
		}
		fmt.Fprintf(&b, "\nbuild:\n  os: linux\n  arch: %s\n  binary: %s\n  include:\n    - public\n  command: |\n", arch, bin)
		if opts.HasFrontend {
			b.WriteString("    npm ci\n    npm run build\n")
		}
		b.WriteString("    mkdir -p \"$LARAVEL_DEPLOY_OUT/public\"\n")
		if opts.Runtime == config.RuntimeRust {
			fmt.Fprintf(&b, "    cargo build --release\n    cp \"target/release/%s\" \"$LARAVEL_DEPLOY_OUT/%s\"\n", bin, bin)
		} else {
			fmt.Fprintf(&b, "    CGO_ENABLED=0 GOOS=\"$LARAVEL_DEPLOY_OS\" GOARCH=\"$LARAVEL_DEPLOY_ARCH\" go build -trimpath -ldflags=\"-s -w\" -o \"$LARAVEL_DEPLOY_OUT/%s\" .\n", bin)
		}
		b.WriteString("    if [ -d public ]; then cp -R public/. \"$LARAVEL_DEPLOY_OUT/public/\"; fi\n")
		b.WriteString("    rm -f \"$LARAVEL_DEPLOY_OUT/public/hot\"\n")
	}

	b.WriteString("\nrollout:\n")
	if opts.WithMigrate {
		if opts.Runtime == config.RuntimePHP {
			b.WriteString("  - run: [\"php-cli\", \"artisan\", \"migrate\", \"--force\"]\n")
		} else {
			b.WriteString("  - run: [\"migrate\", \"--force\"]\n")
		}
		b.WriteString("    on: primary\n")
	}
	if hasWeb {
		b.WriteString("  - mode: web\n")
	}
	if hasWorker {
		b.WriteString("  - mode: worker\n")
	}
	if hasSchedule {
		b.WriteString("  - mode: schedule\n")
	}

	b.WriteString("\nservices:\n")
	if hasWeb {
		if opts.Runtime == config.RuntimePHP {
			b.WriteString(`  web:
    mode: web
    command: ["php-cli", "artisan", "octane:frankenphp", "--host={{host}}", "--port={{port}}", "--caddyfile=./Caddyfile"]
    listen: 127.0.0.1:8080
    replicas: 1
    health_path: /up
    health_timeout: 30s
    streaming: true
    shutdown_timeout: 60s
    memory_limit: 1GiB
    max_memory_restart: 1536MiB
    cpu_cores: 2
`)
		} else {
			b.WriteString(`  web:
    mode: web
    command: ["serve"]
    listen: 127.0.0.1:8080
    replicas: 1
    port_env: SERVER_PORT
    host_env: SERVER_HOST
    health_path: /up
    health_timeout: 30s
    health_interval: 200ms
    streaming: true
    shutdown_timeout: 120s
    memory_limit: 512MiB
    max_memory_restart: 800MiB
    cpu_cores: 2
`)
		}
	}
	if hasWorker {
		if opts.Runtime == config.RuntimePHP {
			b.WriteString(`
  queue-default:
    mode: worker
    command: ["php-cli", "artisan", "queue:work", "--queue=default", "--tries=3", "--max-time=3600"]
    restart_command: ["php-cli", "artisan", "queue:restart"]
    replicas: 2
    min_ready: 2s
    shutdown_timeout: 120s
    nice: 5
`)
		} else {
			b.WriteString(`
  queue-default:
    mode: worker
    command: ["queue:work", "--queue=default"]
    restart_command: ["queue:restart"]
    replicas: 1
    min_ready: 2s
    shutdown_timeout: 60s
    nice: 5
`)
		}
	}
	if hasSchedule {
		if opts.Runtime == config.RuntimePHP {
			b.WriteString(`
  schedule:
    mode: schedule
    command: ["php-cli", "artisan", "schedule:run"]
    shutdown_timeout: 5m
    nice: 10
`)
		} else {
			b.WriteString(`
  schedule:
    mode: schedule
    command: ["schedule:run"]
    shutdown_timeout: 5m
    nice: 10
`)
		}
	}

	if opts.Runtime == config.RuntimePHP {
		b.WriteString(`
tasks:
  migrate:
    description: 执行数据库迁移
    app: ["php-cli", "artisan", "migrate", "--force"]
  route-list:
    description: 查看全部路由
    app: ["php-cli", "artisan", "route:list"]
`)
	} else {
		b.WriteString(`
tasks:
  migrate:
    description: 执行数据库迁移
    app: ["migrate", "--force"]
  route-list:
    description: 查看全部路由
    app: ["route:list"]
`)
	}
	return []byte(b.String())
}

// RenderTargetYAML 生成 deploy/targets/<target>/laravel-deploy.yaml 内容。
func RenderTargetYAML(opts Options) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "host: %s\n", opts.SSHHost)
	if proxyJump := strings.TrimSpace(opts.ProxyJump); proxyJump != "" {
		fmt.Fprintf(&b, "proxy_jump: %s\n", proxyJump)
	}
	if opts.RemoteDir != "" && opts.RemoteDir != "/var/www/"+opts.App {
		fmt.Fprintf(&b, "remote_dir: %s\n", opts.RemoteDir)
	}
	if opts.ServiceUser != "" && opts.ServiceUser != opts.App {
		fmt.Fprintf(&b, "service_user: %s\n", opts.ServiceUser)
	}
	return []byte(b.String())
}

// WriteFiles 写入项目与目标配置文件并通过 config.LoadWithTarget 验证合法性。
func WriteFiles(opts Options) (Result, error) {
	if opts.Dir == "" {
		opts.Dir = "."
	}
	projPath := filepath.Join(opts.Dir, "laravel-deploy.yaml")
	targetDir := filepath.Join(opts.Dir, "deploy", "targets", opts.Target)
	targetPath := filepath.Join(targetDir, "laravel-deploy.yaml")

	if !opts.Force {
		if fileExists(projPath) {
			return Result{}, fmt.Errorf("%s 已存在，如需覆盖请传入 --force", projPath)
		}
		if fileExists(targetPath) {
			return Result{}, fmt.Errorf("%s 已存在，如需覆盖请传入 --force", targetPath)
		}
	}

	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return Result{}, fmt.Errorf("create target dir %s: %w", targetDir, err)
	}
	if err := os.WriteFile(projPath, RenderProjectYAML(opts), 0o644); err != nil {
		return Result{}, fmt.Errorf("write %s: %w", projPath, err)
	}
	if err := os.WriteFile(targetPath, RenderTargetYAML(opts), 0o644); err != nil {
		return Result{}, fmt.Errorf("write %s: %w", targetPath, err)
	}

	if _, err := config.LoadWithTarget(projPath, opts.Target); err != nil {
		return Result{}, fmt.Errorf("validate generated config: %w", err)
	}

	updatedGitignore, err := ensureGitignoreEntries(filepath.Join(opts.Dir, ".gitignore"))
	if err != nil {
		return Result{}, err
	}

	return Result{
		ProjectConfigPath: projPath,
		TargetConfigPath:  targetPath,
		UpdatedGitignore:  updatedGitignore,
	}, nil
}

func ensureGitignoreEntries(path string) (bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	text := string(data)
	entries := []string{"*.pkg", "deploy/targets/*/.env", "/.laravel-deploy/"}
	var missing []string
	for _, entry := range entries {
		if !strings.Contains(text, entry) {
			missing = append(missing, entry)
		}
	}
	if len(missing) == 0 {
		return false, nil
	}

	var b strings.Builder
	b.WriteString(text)
	if len(text) > 0 && !strings.HasSuffix(text, "\n") {
		b.WriteByte('\n')
	}
	b.WriteString("\n# laravel-deploy 产物与目标环境密钥\n")
	for _, entry := range missing {
		b.WriteString(entry)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		return false, err
	}
	return true, nil
}

func normalizeAppName(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = nonAppNameChars.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-_")
	if s == "" || (s[0] < 'a' || s[0] > 'z') && (s[0] < '0' || s[0] > '9') {
		return "laravel-app"
	}
	return s
}

func parseCargoPackageName(content string) string {
	inPackage := false
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") {
			inPackage = trimmed == "[package]"
			continue
		}
		if !inPackage || !strings.HasPrefix(trimmed, "name") {
			continue
		}
		parts := strings.SplitN(trimmed, "=", 2)
		if len(parts) == 2 {
			val := strings.Trim(strings.TrimSpace(parts[1]), `"'`)
			if val != "" {
				return val
			}
		}
	}
	return ""
}

func readGitOutput(dir string, args ...string) string {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func fileExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.Mode().IsRegular()
}

func dirExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}
