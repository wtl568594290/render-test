package main

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// EnvSource 标记配置值的来源，便于启动日志排查“到底读到了哪一份”
type EnvSource string

const (
	SourceOS      EnvSource = "os-env"
	SourceDotEnv  EnvSource = ".env"
	SourceDefault EnvSource = "default"
)

// envResolver 统一的配置读取入口：OS 环境变量优先，.env 兜底。
// 规则：
//  1. OS 环境变量存在且非空 -> 用它；
//  2. 否则 .env 中的同名键非空 -> 用它；
//  3. 都为空 -> 用调用方给的默认值。
//
// 空字符串视为“未设置”，因此把 OS 变量置空后仍能回落到 .env 中的值。
// 不写回进程环境变量，避免污染子进程与后续逻辑。
type envResolver struct {
	dotenv     map[string]string
	dotenvPath string
}

// newEnvResolver 读取 .env（当前工作目录 -> 可执行文件目录，命中第一个即止）
func newEnvResolver() *envResolver {
	r := &envResolver{dotenv: map[string]string{}}
	for _, path := range dotEnvCandidates() {
		vals, err := parseDotEnvFile(path)
		if err != nil {
			continue
		}
		r.dotenv = vals
		r.dotenvPath = path
		break
	}
	return r
}

// Get 按 OS env -> .env -> 默认值 的顺序取值
func (r *envResolver) Get(key, def string) (string, EnvSource) {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v, SourceOS
	}
	if v := strings.TrimSpace(r.dotenv[key]); v != "" {
		return v, SourceDotEnv
	}
	return def, SourceDefault
}

// dotEnvCandidates 返回 .env 候选路径（去重、保持顺序）
func dotEnvCandidates() []string {
	dirs := make([]string, 0, 2)
	if wd, err := os.Getwd(); err == nil {
		dirs = append(dirs, wd)
	}
	if exe, err := os.Executable(); err == nil {
		if dir := filepath.Dir(exe); len(dirs) == 0 || dir != dirs[0] {
			dirs = append(dirs, dir)
		}
	}
	out := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		out = append(out, filepath.Join(dir, ".env"))
	}
	return out
}

// parseDotEnvFile 解析 .env 文件为 map
func parseDotEnvFile(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	vals := make(map[string]string)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		key, val, ok := parseDotEnvLine(sc.Text())
		if !ok {
			continue
		}
		vals[key] = expandDotEnvValue(val, vals)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(vals) == 0 {
		return nil, fmt.Errorf("no key found in %s", path)
	}
	return vals, nil
}

// parseDotEnvLine 解析单行，支持 # 注释、export 前缀、成对引号、行内注释
func parseDotEnvLine(raw string) (key, val string, ok bool) {
	line := strings.TrimSpace(raw)
	if line == "" || strings.HasPrefix(line, "#") {
		return "", "", false
	}
	line = strings.TrimPrefix(line, "export ")
	key, val, found := strings.Cut(line, "=")
	if !found {
		return "", "", false
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return "", "", false
	}

	val = strings.TrimSpace(val)
	switch {
	case len(val) >= 2 && val[0] == '"' && val[len(val)-1] == '"':
		// 双引号：支持 \n \t \" 转义
		val = strings.NewReplacer(`\n`, "\n", `\t`, "\t", `\"`, `"`, `\\`, `\`).Replace(val[1 : len(val)-1])
	case len(val) >= 2 && val[0] == '\'' && val[len(val)-1] == '\'':
		val = val[1 : len(val)-1] // 单引号：原样保留
	default:
		if i := strings.Index(val, " #"); i >= 0 {
			val = strings.TrimSpace(val[:i])
		}
	}
	return key, val, true
}

// expandDotEnvValue 展开 ${VAR} / $VAR：优先本文件已解析的键，其次 OS 环境变量
func expandDotEnvValue(val string, parsed map[string]string) string {
	if !strings.Contains(val, "$") {
		return val
	}
	return os.Expand(val, func(name string) string {
		if v, ok := parsed[name]; ok {
			return v
		}
		return os.Getenv(name)
	})
}

// appConfig 启动期配置
type appConfig struct {
	Addr          string // 监听地址，如 :8080
	SyncRemoteURL string // 为空表示不同步
	SyncProxy     string // auto(默认)/off/显式代理地址
}

// loadConfig 汇总所有配置并打印来源
func loadConfig(r *envResolver) appConfig {
	if r.dotenvPath != "" {
		logf("env", "loaded %s (%d keys)", r.dotenvPath, len(r.dotenv))
	} else {
		logf("env", "no .env found, using os-env only")
	}

	cfg := appConfig{}

	if v, src := r.Get("ADDR", ""); v != "" {
		cfg.Addr = v
		logf("env", "ADDR=%s (%s)", v, src)
	} else {
		port, src := r.Get("PORT", "8080")
		cfg.Addr = ":" + strings.TrimPrefix(port, ":")
		logf("env", "PORT=%s (%s)", port, src)
	}

	if v, src := r.Get("SYNC_REMOTE_URL", ""); v != "" {
		cfg.SyncRemoteURL = v
		logf("env", "SYNC_REMOTE_URL=%s (%s)", v, src)
	} else {
		logf("env", "SYNC_REMOTE_URL not set, remote sync disabled")
	}

	cfg.SyncProxy, _ = r.Get("SYNC_PROXY", "auto")
	return cfg
}
