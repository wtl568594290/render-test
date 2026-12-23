package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/mattn/go-ieproxy"
)

// syncHTTPClient 同步专用客户端，由 main 按 SYNC_PROXY 配置后赋值
var syncHTTPClient *http.Client

// newSyncHTTPClient 按 SYNC_PROXY 配置构造客户端：
//   - auto（默认）/ 空：自动探测系统代理，Windows 读 IE/WinHTTP 设置与 PAC
//   - off / none / direct：直连，不使用任何代理
//   - 其它值：视为显式代理地址，如 http://127.0.0.1:7890
func newSyncHTTPClient(proxyMode string) *http.Client {
	transport := &http.Transport{
		Proxy:                 resolveProxyFunc(proxyMode),
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   syncConcurrency, // 与并发下载数对齐，复用连接
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   30 * time.Second,
	}
}

// resolveProxyFunc 把 SYNC_PROXY 配置解析成 Transport.Proxy
func resolveProxyFunc(proxyMode string) func(*http.Request) (*url.URL, error) {
	switch strings.ToLower(strings.TrimSpace(proxyMode)) {
	case "", "auto", "system":
		logf("sync", "proxy: system auto-detect (ieproxy)")
		return ieproxy.GetProxyFunc()
	case "off", "none", "direct", "no":
		logf("sync", "proxy: disabled (direct)")
		return nil
	default:
		u, err := url.Parse(proxyMode)
		if err != nil || u.Host == "" {
			logf("sync", "proxy: invalid %q, fallback to system auto-detect", proxyMode)
			return ieproxy.GetProxyFunc()
		}
		logf("sync", "proxy: explicit %s", u.Redacted())
		return http.ProxyURL(u)
	}
}

// syncDocResp 是远端 GET /doc 的响应结构，与本服务的返回保持一致
type syncDocResp struct {
	Message string          `json:"message"`
	Data    []FileInfoShortT `json:"data"`
}

// syncFromRemote 在启动时从 remoteBase 指向的服务器同步文档列表与图片。
// 远端 API 与本服务一致：
//
//	GET /doc             -> {"message":"success","data":[FileInfoShortT...]}
//	GET /img?name=&hash= -> 图片二进制
//
// remoteBase 为空时直接返回，不影响本地行为。
func syncFromRemote(remoteBase string) error {
	base := strings.TrimRight(strings.TrimSpace(remoteBase), "/")
	if base == "" {
		return nil
	}
	if _, err := url.Parse(base); err != nil {
		return fmt.Errorf("invalid SYNC_REMOTE_URL %q: %w", base, err)
	}

	logf("sync", "start from %s", base)
	docList, err := fetchRemoteDocList(base)
	if err != nil {
		return err
	}

	// 收集去重后仍需下载的图片（已在内存索引中的跳过）
	pending := make([]ImgBrief, 0)
	seen := make(map[string]struct{})
	for _, doc := range docList {
		for _, img := range doc.ImgBaseNames {
			key := img.GetHashName()
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			if StorageMap.has(key) {
				continue
			}
			pending = append(pending, img)
		}
	}

	okCount := downloadImages(base, pending)

	// 文档列表整体替换为远端内容
	DocList = docList
	logf("sync", "done, %d docs, %d/%d images (concurrency=%d)", len(docList), okCount, len(seen), syncConcurrency)
	return nil
}

// syncConcurrency 图片并发下载上限
const syncConcurrency = 10

// downloadImages 以最多 syncConcurrency 个 goroutine 并行下载图片，
// 返回成功写入的文件数。StorageMap 只在本函数内用 mutex 保护写入，
// sync 阶段服务尚未启动，不存在并发读。
func downloadImages(base string, imgs []ImgBrief) int {
	if len(imgs) == 0 {
		return 0
	}
	workers := syncConcurrency
	if workers > len(imgs) {
		workers = len(imgs)
	}

	sem := make(chan struct{}, workers)
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		okCount int
	)
	logf("sync", "downloading %d images with %d workers", len(imgs), workers)

	for _, img := range imgs {
		wg.Add(1)
		sem <- struct{}{}
		go func(img ImgBrief) {
			defer wg.Done()
			defer func() { <-sem }()

			path, err := downloadImage(base, img)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				logf("sync", "fetch img %s failed: %v", img.GetHashName(), err)
				return
			}
			StorageMap.add(img.GetHashName(), path)
			okCount++
		}(img)
	}
	wg.Wait()
	return okCount
}

// fetchRemoteDocList 拉取远端文档列表
func fetchRemoteDocList(base string) ([]FileInfoShortT, error) {
	resp, err := syncHTTPClient.Get(base + "/doc")
	if err != nil {
		return nil, fmt.Errorf("get %s/doc: %w", base, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("get %s/doc: status %d: %s", base, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out syncDocResp
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode %s/doc: %w", base, err)
	}
	return out.Data, nil
}

// downloadImage 下载单张图片到 images/<hash><ext>，返回落盘路径。
// 先写临时文件再原子 rename，避免同名文件被并发写坏。
func downloadImage(base string, img ImgBrief) (string, error) {
	path := filepath.Join(ImgDir, img.Hash+img.Ext)
	if _, err := os.Stat(path); err == nil {
		return path, nil // 已存在则直接复用
	}

	q := url.Values{}
	q.Set("name", img.Name)
	q.Set("hash", img.Hash)
	resp, err := syncHTTPClient.Get(base + "/img?" + q.Encode())
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", fmt.Errorf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".sync-*"+img.Ext)
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	if _, err := io.Copy(tmp, resp.Body); err != nil {
		tmp.Close()
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	return path, nil
}
