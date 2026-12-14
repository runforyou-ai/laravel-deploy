package setup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/charmbracelet/huh"
	"github.com/runforyou-ai/laravel-deploy/internal/config"
)

var nonAppNameChars = regexp.MustCompile(`[^a-z0-9_-]+`)

// DetectedProject 保存从 Laravel Go 项目根目录自动嗅探的特征。
type DetectedProject struct {
	Dir           string
	AppName       string
	HasFrontend   bool
	HasMigrations bool
}

// Options 定义 setup 生成配置文件所需的参数集合。
type Options struct {
	Dir         string
	App         string
	Services    []string
	WithMigrate bool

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

// DetectProject 扫描项目目录，自动识别前端与数据库迁移目录。
func DetectProject(dir string) DetectedProject {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		absDir = dir
	}
	return DetectedProject{
		Dir:           absDir,
		AppName:       normalizeAppName(filepath.Base(absDir)),
		HasFrontend:   fileExists(filepath.Join(absDir, "package.json")),
		HasMigrations: dirExists(filepath.Join(absDir, "database", "migrations")) || dirExists(filepath.Join(absDir, "migrations")),
	}
}

// DefaultOptions 根据探测结果组装默认 Laravel Go 部署参数。
func DefaultOptions(d DetectedProject) Options {
	appName := normalizeAppName(d.AppName)
	return Options{
		Dir:         d.Dir,
		App:         appName,
		Services:    []string{config.ModeWeb, config.ModeSchedule},
		WithMigrate: d.HasMigrations,
		Target:      "prod",
		SSHHost:     "ubuntu@127.0.0.1",
		Arch:        "amd64",
		RemoteDir:   "/var/www/" + appName,
		ServiceUser: appName,
	}
}

// PromptInteractive 通过终端交互向导确认项目与目标服务器参数。
func PromptInteractive(opts Options) (Options, error) {
	theme := huh.ThemeCharm()
	initialApp := opts.App

	step1 := huh.NewForm(
		huh.NewGroup(
			huh.NewInput().
				Title("应用名称").
				Description("仅允许小写字母、数字、短横线与下划线").
				Value(&opts.App).
				Validate(func(v string) error {
					if !config.ValidName(v) {
						return errors.New("名称仅支持小写字母、数字、- 和 _，且以字母或数字开头")
					}
					return nil
				}),
			huh.NewMultiSelect[string]().
				Title("需要托管的服务").
				Options(
					huh.NewOption("Web HTTP 服务 (web)", config.ModeWeb),
					huh.NewOption("后台队列消费 (worker)", config.ModeWorker),
					huh.NewOption("整分钟定时调度 (schedule / systemd.timer)", config.ModeSchedule),
				).
				Value(&opts.Services).
				Validate(func(v []string) error {
					if len(v) == 0 {
						return errors.New("至少选择一个服务")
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
				Description("经由跳板机连接时填写（如 jump@1.2.3.4），留空则直连").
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
		),
	).WithTheme(theme)
	if err := step2.Run(); err != nil {
		return Options{}, err
	}
	return opts, nil
}

// RenderProjectYAML 生成极简 Laravel Go 项目根目录配置。
func RenderProjectYAML(opts Options) []byte {
	hasWeb := slices.Contains(opts.Services, config.ModeWeb)
	hasWorker := slices.Contains(opts.Services, config.ModeWorker)
	hasSchedule := slices.Contains(opts.Services, config.ModeSchedule)

	arch := opts.Arch
	if arch == "" {
		arch = "amd64"
	}

	var b strings.Builder
	fmt.Fprintf(&b, "app: %s\n", opts.App)
	fmt.Fprintf(&b, "default_target: %s\n", opts.Target)
	if opts.WithMigrate {
		b.WriteString("migrate: true\n")
	}
	b.WriteString("shared_dirs:\n  - storage\n\n")
	fmt.Fprintf(&b, "build:\n  arch: %s\n", arch)

	b.WriteString("\nservices:\n")
	if hasWeb {
		b.WriteString(`  web:
    mode: web
    listen: 127.0.0.1:8080
    replicas: 1
    health_path: /up
    streaming: true
    shutdown_timeout: 120s
    memory_limit: 512MiB
    cpu_cores: 2
`)
	}
	if hasWorker {
		b.WriteString(`
  queue-default:
    mode: worker
    command: ["queue:work", "--queue=default"]
    replicas: 1
    shutdown_timeout: 60s
    memory_limit: 512MiB
    nice: 5
`)
	}
	if hasSchedule {
		b.WriteString(`
  schedule:
    mode: schedule
    shutdown_timeout: 5m
    nice: 10
`)
	}
	return []byte(b.String())
}

// RenderTargetYAML 生成 deploy/targets/<target>/laravel-deploy.yaml。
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

// WriteFiles 校验生成的项目与目标配置，校验通过后再落盘写入磁盘。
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

	projBytes := RenderProjectYAML(opts)
	targetBytes := RenderTargetYAML(opts)

	// 先在临时目录中完整加载校验，避免非法参数在目标目录残留损坏配置。
	verifyDir, err := os.MkdirTemp("", "laravel-deploy-setup-verify-*")
	if err != nil {
		return Result{}, fmt.Errorf("create verify dir: %w", err)
	}
	defer os.RemoveAll(verifyDir)

	verifyProj := filepath.Join(verifyDir, "laravel-deploy.yaml")
	verifyTargetDir := filepath.Join(verifyDir, "deploy", "targets", opts.Target)
	if err := os.MkdirAll(verifyTargetDir, 0o755); err != nil {
		return Result{}, fmt.Errorf("create verify target dir: %w", err)
	}
	if err := os.WriteFile(verifyProj, projBytes, 0o644); err != nil {
		return Result{}, fmt.Errorf("write verify config: %w", err)
	}
	if err := os.WriteFile(filepath.Join(verifyTargetDir, "laravel-deploy.yaml"), targetBytes, 0o644); err != nil {
		return Result{}, fmt.Errorf("write verify target config: %w", err)
	}
	if _, err := config.LoadWithTarget(verifyProj, opts.Target); err != nil {
		return Result{}, fmt.Errorf("validate generated config: %w", err)
	}

	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return Result{}, fmt.Errorf("create target dir %s: %w", targetDir, err)
	}
	if err := os.WriteFile(projPath, projBytes, 0o644); err != nil {
		return Result{}, fmt.Errorf("write %s: %w", projPath, err)
	}
	if err := os.WriteFile(targetPath, targetBytes, 0o644); err != nil {
		return Result{}, fmt.Errorf("write %s: %w", targetPath, err)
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
	entries := []string{"deploy/targets/*/.env"}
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
	b.WriteString("\n# laravel-deploy 目标环境密钥\n")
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
	if s == "" {
		return "laravel-app"
	}
	return s
}

func fileExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.Mode().IsRegular()
}

func dirExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}
