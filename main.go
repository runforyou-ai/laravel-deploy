// Command laravel-deploy 提供跨语言应用打包、零停机本地守护进程及基于 SSH 的单机/多机滚动部署 CLI。
package main

import (
	"os"

	"github.com/runforyou-ai/laravel-deploy/cmd"
)

func main() {
	os.Exit(cmd.Execute())
}
