// @title Nexus Core API
// @version 0.0.1
// @description 简易个人订阅制软件管理平台 API
// @host localhost:8080
// @BasePath /
// @schemes http
// @Security AdminBearer
// @securityDefinitions.apikey AdminBearer
// @in header
// @name Authorization
// @description 输入 Bearer 和空格，再附管理员令牌。只用于管理接口。
// @securityDefinitions.apikey NodeBearer
// @in header
// @name Authorization
// @description 输入 Bearer 和空格，再附注册时领取的节点令牌。需要开启远控。

package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err := run(ctx, os.Args[1:])
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "Nexus Core:", err)
		os.Exit(1)
	}
}
