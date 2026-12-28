package netease

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kbsonlong/xiaoai-music/internal/model"
)

// fixtureServer 起一个按 API 路径回放 testdata 金样 JSON 的 stub 服务，
// 同时记录最后一次请求的 UA 与查询串供断言用。
func fixtureServer(t *testing.T) (*httptest.Server, *captured) {
	t.Helper()
	cap := &captured{}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		cap.ua = r.Header.Get("User-Agent")
		cap.rawQuery = r.URL.RawQuery
		var fixture string
		switch {
		case strings.Contains(r.URL.Path, "/api/search/get"):
			fixture = "search_ok.json"
		case strings.Contains(r.URL.Path, "/api/song/enhance/player/url"):
			// 按歌曲 id 选择对应金样
			switch {
			case strings.Contains(r.URL.RawQuery, "456789"):
				fixture = "songurl_free_trial.json"
			case strings.Contains(r.URL.RawQuery, "999001"):
				fixture = "songurl_nolicense.json"
			default:
				fixture = "songurl_ok.json"
			}
		default:
			http.NotFound(w, r)
			return
		}
		data, err := os.ReadFile(filepath.Join("testdata", fixture))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(data)
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts, cap
}

type captured struct {
	ua       string
	rawQuery string
}

// stubResponse 按 JSON 字面量起一个单响应 stub。
func stubResponse(t *testing.T, body string, status int) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	t.Cleanup(ts.Close)
	return ts
}

func TestSearch(t *testing.T) {
	ts, cap := fixtureServer(t)
	c := New(WithBaseURL(ts.URL))
	tracks, err := c.Search(context.Background(), "晴天 周杰伦")
	if err != nil {
		t.Fatal(err)
	}
	if len(tracks) != 2 {
		t.Fatalf("期望 2 条结果, 得到 %d: %+v", len(tracks), tracks)
	}
	first := tracks[0]
	if first.ID != "186016" || first.Title != "晴天" || first.Artist != "周杰伦、杨瑞代" {
		t.Errorf("第一首解析错误: %+v", first)
	}
	if first.Source != "netease" {
		t.Errorf("Source 应为 netease: %+v", first)
	}
	if second := tracks[1]; second.Artist != "相川七瀬" {
		t.Errorf("多歌手应以、连接: %+v", second)
	}
	if !strings.Contains(cap.rawQuery, "s=") || !strings.Contains(cap.rawQuery, "type=1") || !strings.Contains(cap.rawQuery, "limit=10") {
		t.Errorf("搜索参数不对: %q", cap.rawQuery)
	}
	if !isBrowserUA(cap.ua) {
		t.Errorf("应使用浏览器 UA, 得到 %q", cap.ua)
	}
}

// isBrowserUA 粗判 UA 像 Chrome。
func isBrowserUA(ua string) bool {
	return strings.Contains(ua, "Mozilla/5.0") && strings.Contains(ua, "Chrome")
}

func TestStreamURLPlayable(t *testing.T) {
	ts, cap := fixtureServer(t)
	c := New(WithBaseURL(ts.URL))
	url, err := c.StreamURL(context.Background(), model.Track{ID: "186016"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(url, "http://m701.music.126.net/") {
		t.Errorf("应返回直链, 得到 %q", url)
	}
	if !strings.Contains(cap.rawQuery, "ids=%5B186016%5D") && !strings.Contains(cap.rawQuery, "ids=[186016]") {
		t.Errorf("取链参数 ids=[186016] 不对: %q", cap.rawQuery)
	}
	if !strings.Contains(cap.rawQuery, "br=128000") {
		t.Errorf("取链参数 br=128000 不对: %q", cap.rawQuery)
	}
}

func TestStreamURLUnplayable(t *testing.T) {
	ts, _ := fixtureServer(t)
	c := New(WithBaseURL(ts.URL))

	// 免费试听片段 → 视为不可播
	if _, err := c.StreamURL(context.Background(), model.Track{ID: "456789"}); err == nil {
		t.Error("freeTrial 应判为不可播")
	}
	// code=404 / url=null → 不可播
	if _, err := c.StreamURL(context.Background(), model.Track{ID: "999001"}); err == nil {
		t.Error("url 为空应判为不可播")
	}
}

func TestStreamURLErrorResponses(t *testing.T) {
	// 顶层 code != 200
	ts := stubResponse(t, `{"code": 400}`, 200)
	c := New(WithBaseURL(ts.URL))
	if _, err := c.StreamURL(context.Background(), model.Track{ID: "1"}); err == nil {
		t.Error("顶层 code!=200 应报错")
	}

	// data 数组为空
	ts2 := stubResponse(t, `{"data": [], "code": 200}`, 200)
	c2 := New(WithBaseURL(ts2.URL))
	if _, err := c2.StreamURL(context.Background(), model.Track{ID: "1"}); err == nil {
		t.Error("空 data 应报错")
	}

	// HTTP 500
	ts3 := stubResponse(t, "oops", 500)
	c3 := New(WithBaseURL(ts3.URL))
	if _, err := c3.Search(context.Background(), "x"); err == nil {
		t.Error("HTTP 500 Search 应报错")
	}
	if _, err := c3.StreamURL(context.Background(), model.Track{ID: "1"}); err == nil {
		t.Error("HTTP 500 StreamURL 应报错")
	}
}

func TestSearchBadJSON(t *testing.T) {
	ts := stubResponse(t, "not json", 200)
	c := New(WithBaseURL(ts.URL))
	if _, err := c.Search(context.Background(), "x"); err == nil {
		t.Error("坏 JSON 应报错")
	}
}

func TestSearchEmptyResult(t *testing.T) {
	ts := stubResponse(t, `{"result": {"songs": null}, "code": 200}`, 200)
	c := New(WithBaseURL(ts.URL))
	tracks, err := c.Search(context.Background(), "x")
	if err != nil {
		t.Fatal(err)
	}
	if len(tracks) != 0 {
		t.Errorf("空结果期望 0 条, 得到 %d", len(tracks))
	}
}

func TestStreamURLEmptyID(t *testing.T) {
	ts, _ := fixtureServer(t)
	c := New(WithBaseURL(ts.URL))
	if _, err := c.StreamURL(context.Background(), model.Track{ID: ""}); err == nil {
		t.Error("空 ID 应直接报错，不发请求")
	}
}
