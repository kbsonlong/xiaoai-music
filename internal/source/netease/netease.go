// Package netease 实现网易云音乐的免登录公开 API 客户端。
//
// v1 只用公开接口：
//   - 搜索: GET https://music.163.com/api/search/get?s=<kw>&type=1&limit=10
//   - 取链: GET https://music.163.com/api/song/enhance/player/url?ids=[<id>]&br=128000
//
// code!=200 / url 为空 / 试听片段（freeTrialInfo 非空）一律视为不可播，
// 由上层 FailCache 记录失败，避免反复打网络。
package netease

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/kbsonlong/xiaoai-music/internal/model"
)

// browserUA 用普通浏览器的 UA，网易云对默认 Go UA 更敏感。
const browserUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) " +
	"AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36"

// requestTimeout 是单次请求超时（计划规定 8s）。
const requestTimeout = 8 * time.Second

// Client 是网易云公开接口客户端。
type Client struct {
	baseURL string
	http    *http.Client
}

// Option 用于测试时注入替身地址等。
type Option func(*Client)

// WithBaseURL 覆盖 API 基地址（仅供 httptest 使用）。
func WithBaseURL(u string) Option {
	return func(c *Client) { c.baseURL = u }
}

// New 构造默认客户端：8s 超时、浏览器 UA。
func New(opts ...Option) *Client {
	c := &Client{
		baseURL: "https://music.163.com",
		http: &http.Client{
			Timeout: requestTimeout,
		},
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

// ---- 响应结构（只声明用得到的字段，参照 jukebox/server.js 的真实形状）----

type searchResponse struct {
	Code   int `json:"code"`
	Result struct {
		Songs []struct {
			ID      int64  `json:"id"`
			Name    string `json:"name"`
			Artists []struct {
				Name string `json:"name"`
			} `json:"artists"`
		} `json:"songs"`
	} `json:"result"`
}

type songURLResponse struct {
	Code int `json:"code"`
	Data []struct {
		ID            int64           `json:"id"`
		URL           string          `json:"url"`
		Code          int             `json:"code"`
		FreeTrialInfo json.RawMessage `json:"freeTrialInfo"`
	} `json:"data"`
}

// Search 调公开搜索接口，把歌曲映射成 model.Track（Source=netease）。
func (c *Client) Search(ctx context.Context, query string) ([]model.Track, error) {
	q := url.Values{}
	q.Set("s", query)
	q.Set("type", "1")
	q.Set("limit", "10")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.baseURL+"/api/search/get?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	c.setHeaders(req)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("网易云搜索请求失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("网易云搜索 HTTP %d: %s", resp.StatusCode, string(body))
	}

	var parsed searchResponse
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return nil, fmt.Errorf("网易云搜索响应解析失败: %w", err)
	}
	if parsed.Code != 200 {
		return nil, fmt.Errorf("网易云搜索返回 code=%d", parsed.Code)
	}

	tracks := make([]model.Track, 0, len(parsed.Result.Songs))
	for _, s := range parsed.Result.Songs {
		if s.ID == 0 || s.Name == "" {
			continue
		}
		names := make([]string, 0, len(s.Artists))
		for _, a := range s.Artists {
			if a.Name != "" {
				names = append(names, a.Name)
			}
		}
		tracks = append(tracks, model.Track{
			ID:     strconv.FormatInt(s.ID, 10),
			Title:  strings.TrimSpace(s.Name),
			Artist: strings.Join(names, "、"),
			Source: "netease",
		})
	}
	return tracks, nil
}

// StreamURL 调取链接口返回可直接播放的 URL。
// 不可播（code!=200 / url 空 / 试听片段）返回错误。
func (c *Client) StreamURL(ctx context.Context, track model.Track) (string, error) {
	if track.ID == "" {
		return "", fmt.Errorf("网易云取链缺少歌曲 id")
	}
	q := url.Values{}
	q.Set("ids", "["+track.ID+"]")
	q.Set("br", "128000")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.baseURL+"/api/song/enhance/player/url?"+q.Encode(), nil)
	if err != nil {
		return "", err
	}
	c.setHeaders(req)

	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("网易云取链请求失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", fmt.Errorf("网易云取链 HTTP %d: %s", resp.StatusCode, string(body))
	}

	var parsed songURLResponse
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return "", fmt.Errorf("网易云取链响应解析失败: %w", err)
	}
	if parsed.Code != 200 {
		return "", fmt.Errorf("网易云取链返回 code=%d", parsed.Code)
	}
	if len(parsed.Data) == 0 {
		return "", fmt.Errorf("网易云取链返回空 data (id=%s)", track.ID)
	}
	info := parsed.Data[0]
	if info.Code != 200 {
		return "", fmt.Errorf("网易云歌曲 %s 无版权/下架 (code=%d)", track.ID, info.Code)
	}
	if info.URL == "" {
		return "", fmt.Errorf("网易云歌曲 %s 没给直链", track.ID)
	}
	if len(info.FreeTrialInfo) > 0 && string(info.FreeTrialInfo) != "null" {
		return "", fmt.Errorf("网易云歌曲 %s 仅有试听片段", track.ID)
	}
	return info.URL, nil
}

// setHeaders 统一设置浏览器 UA 与 Referer。
func (c *Client) setHeaders(req *http.Request) {
	req.Header.Set("User-Agent", browserUA)
	req.Header.Set("Referer", "https://music.163.com")
}
