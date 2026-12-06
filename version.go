package main

// appName 是面向用户展示的程序名。
const appName = "flyCode"

// dataDirName 是用户级数据目录名，位于 $HOME 下，存放配置、会话与日志。
const dataDirName = ".flycode"

// Version 是当前发布版本号。构建时可用
// -ldflags "-X main.Version=$(VERSION)" 覆盖，见 Makefile。
var Version = "0.1.0"
