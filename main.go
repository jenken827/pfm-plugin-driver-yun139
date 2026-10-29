// 移动云盘 驱动插件（官方插件）。
//
// 独立仓库分发，编译成一个独立进程，通过 loopback RPC 与 pfm 宿主通信。
// 插件与宿主同权限运行（同一用户、同一文件系统），因此只应发布可信构建。
package main

import (
	_ "github.com/jenken827/pfm-plugin-driver-yun139/driver/yun139"
	"github.com/jenken827/pfm-plugin-sdk/plugin/sdk"
)

func main() {
	sdk.MustServe("yun139")
}
