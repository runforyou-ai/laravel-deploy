// Command laravel-deploy 是面向 Laravel Go 的 systemd 沙箱与零停机部署 CLI。
package main

import (
	"os"

	"github.com/runforyou-ai/laravel-deploy/cmd"
)

func main() {
	os.Exit(cmd.Execute())
}
