package httpcall

import (
	"compress/gzip"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
)

// SkipVerifyTLS 设置是否跳过TLS证书验证
//
// Deprecated: 该全局变量存在并发读写竞态，仅用于兼容旧调用方。
// 新代码请使用 Configure(Options{SkipVerifyTLS: ...}) 在进程启动时一次性配置；
// 在首次请求前设置该变量仍会作为默认客户端的初始值生效。
var SkipVerifyTLS = false

// Options HTTP客户端配置，零值字段使用默认值
type Options struct {
	Timeout               time.Duration // 单次请求整体超时，默认3s
	ConnectTimeout        time.Duration // 建立连接超时，默认2s
	TLSHandshakeTimeout   time.Duration // TLS握手超时，默认2s
	ResponseHeaderTimeout time.Duration // 响应头超时，默认2s
	IdleConnTimeout       time.Duration // 空闲连接回收时间，默认90s
	MaxIdleConns          int           // 全局最大空闲连接数，默认100
	MaxIdleConnsPerHost   int           // 单主机最大空闲连接数，默认50
	SkipVerifyTLS         bool          // 是否跳过TLS证书校验
}

func defaultOptions() Options {
	return Options{
		Timeout:               3 * time.Second,
		ConnectTimeout:        2 * time.Second,
		TLSHandshakeTimeout:   2 * time.Second,
		ResponseHeaderTimeout: 2 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   50,
		SkipVerifyTLS:         SkipVerifyTLS,
	}
}

var (
	clientMu     sync.RWMutex
	sharedClient *http.Client
)

func buildClient(opts Options) *http.Client {
	transport := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   opts.ConnectTimeout,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          opts.MaxIdleConns,
		MaxIdleConnsPerHost:   opts.MaxIdleConnsPerHost,
		IdleConnTimeout:       opts.IdleConnTimeout,
		TLSHandshakeTimeout:   opts.TLSHandshakeTimeout,
		ResponseHeaderTimeout: opts.ResponseHeaderTimeout,
		ExpectContinueTimeout: 1 * time.Second,
		TLSClientConfig:       &tls.Config{InsecureSkipVerify: opts.SkipVerifyTLS},
	}
	return &http.Client{
		Transport: transport,
		Timeout:   opts.Timeout,
	}
}

// Configure 配置全局复用的HTTP客户端（连接池+超时），应在进程启动时调用一次
func Configure(opts Options) {
	def := defaultOptions()
	if opts.Timeout <= 0 {
		opts.Timeout = def.Timeout
	}
	if opts.ConnectTimeout <= 0 {
		opts.ConnectTimeout = def.ConnectTimeout
	}
	if opts.TLSHandshakeTimeout <= 0 {
		opts.TLSHandshakeTimeout = def.TLSHandshakeTimeout
	}
	if opts.ResponseHeaderTimeout <= 0 {
		opts.ResponseHeaderTimeout = def.ResponseHeaderTimeout
	}
	if opts.IdleConnTimeout <= 0 {
		opts.IdleConnTimeout = def.IdleConnTimeout
	}
	if opts.MaxIdleConns <= 0 {
		opts.MaxIdleConns = def.MaxIdleConns
	}
	if opts.MaxIdleConnsPerHost <= 0 {
		opts.MaxIdleConnsPerHost = def.MaxIdleConnsPerHost
	}

	newClient := buildClient(opts)
	clientMu.Lock()
	old := sharedClient
	sharedClient = newClient
	clientMu.Unlock()
	if old != nil {
		old.CloseIdleConnections()
	}
}

func getClient() *http.Client {
	clientMu.RLock()
	c := sharedClient
	clientMu.RUnlock()
	if c != nil {
		return c
	}

	clientMu.Lock()
	defer clientMu.Unlock()
	if sharedClient == nil {
		sharedClient = buildClient(defaultOptions())
	}
	return sharedClient
}

// Get 发起一个Get请求
func Get(url string) (string, error) {
	return GetWithContext(context.Background(), url)
}

// GetWithContext 发起一个带context的Get请求
func GetWithContext(ctx context.Context, url string) (string, error) {
	return do(ctx, http.MethodGet, url, nil, nil)
}

// Post 发起一个Post请求
func Post(url string, headers map[string]string, body io.Reader) (string, error) {
	return PostWithContext(context.Background(), url, headers, body)
}

// PostWithContext 发起一个带context的Post请求
func PostWithContext(ctx context.Context, url string, headers map[string]string, body io.Reader) (string, error) {
	return do(ctx, http.MethodPost, url, headers, body)
}

// 远程请求
func do(ctx context.Context, method, url string, headers map[string]string, reqBody io.Reader) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	// 准备请求正文
	req, err := http.NewRequestWithContext(ctx, method, url, reqBody)
	if err != nil {
		logrus.Errorf("httpcall %s %s create request error::%s", method, url, err.Error())
		return "", err
	}
	// 设置“内容类型”标头（不修改调用方传入的headers）
	if len(headers) == 0 {
		req.Header.Set("Content-Type", "application/json")
	} else {
		for key, value := range headers {
			req.Header.Add(key, value)
		}
	}

	rsp, err := getClient().Do(req)
	if err != nil {
		logrus.Errorf("httpcall %s %s do request error::%s", method, url, err.Error())
		return "", err
	}
	defer rsp.Body.Close()

	// 读取响应正文
	var reader io.Reader = rsp.Body
	if rsp.Header.Get("Content-Encoding") == "gzip" {
		gzipReader, gerr := gzip.NewReader(rsp.Body)
		if gerr != nil {
			logrus.Errorf("httpcall %s %s gzip reader error::%s", method, url, gerr.Error())
			return "", gerr
		}
		defer gzipReader.Close()
		reader = gzipReader
	}
	bodyByte, err := io.ReadAll(reader)
	if err != nil {
		logrus.Errorf("httpcall %s %s read response error::%s", method, url, err.Error())
		return "", err
	}

	// 校验HTTP状态码
	if rsp.StatusCode < http.StatusOK || rsp.StatusCode >= http.StatusMultipleChoices {
		err = fmt.Errorf("http status %d", rsp.StatusCode)
		logrus.Errorf("httpcall %s %s response error::%s", method, url, err.Error())
		return string(bodyByte), err
	}

	return string(bodyByte), nil
}
