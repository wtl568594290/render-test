package main

import "log"

// logf 统一带模块前缀的启动日志，例如 [env] / [sync]
func logf(module, format string, args ...any) {
	log.Printf("["+module+"] "+format, args...)
}
