package voice

import "testing"

// 黄金样本：指令解析表驱动用例。
// 覆盖默认正则集的每条规则、中文标点、首尾空白、非指令句。
func TestParse(t *testing.T) {
	p := NewParser()

	tests := []struct {
		name  string
		query string
		want  Command
		ok    bool
	}{
		{name: "播放歌曲_歌名", query: "播放歌曲晴天", want: Command{Action: ActionPlay, Arg: "晴天"}, ok: true},
		{name: "播放歌曲_带空白", query: "  播放歌曲 海阔天空 ", want: Command{Action: ActionPlay, Arg: "海阔天空"}, ok: true},
		{name: "播放歌曲_句号结尾", query: "播放歌曲七里香。", want: Command{Action: ActionPlay, Arg: "七里香"}, ok: true},
		{name: "歌手歌_基本", query: "播放周杰伦的歌", want: Command{Action: ActionPlay, Arg: "周杰伦"}, ok: true},
		{name: "歌手歌_中文逗号", query: "播放林俊杰的歌，", want: Command{Action: ActionPlay, Arg: "林俊杰"}, ok: true},
		{name: "来一首_歌名", query: "来一首稻香", want: Command{Action: ActionPlay, Arg: "稻香"}, ok: true},
		{name: "来一首_感叹号", query: "来一首《青花瓷》！", want: Command{Action: ActionPlay, Arg: "《青花瓷》"}, ok: true},
		{name: "暂停", query: "暂停", want: Command{Action: ActionPause}, ok: true},
		{name: "暂停_空白", query: " 暂停 ", want: Command{Action: ActionPause}, ok: true},
		{name: "继续", query: "继续", want: Command{Action: ActionResume}, ok: true},
		{name: "下一首", query: "下一首", want: Command{Action: ActionSkip}, ok: true},
		{name: "音量调大", query: "音量调大", want: Command{Action: ActionVolumeUp}, ok: true},
		{name: "音量调小", query: "音量调小", want: Command{Action: ActionVolumeDown}, ok: true},
		{name: "音量数字", query: "音量50", want: Command{Action: ActionVolumeSet, Arg: "50"}, ok: true},
		{name: "音量数字_空格", query: "音量 30", want: Command{Action: ActionVolumeSet, Arg: "30"}, ok: true},
		{name: "音量超上限_夹紧100", query: "音量150", want: Command{Action: ActionVolumeSet, Arg: "100"}, ok: true},
		{name: "音量下限", query: "音量0", want: Command{Action: ActionVolumeSet, Arg: "0"}, ok: true},
		{name: "非指令_普通对话", query: "今天天气怎么样", ok: false},
		{name: "非指令_空串", query: "", ok: false},
		{name: "非指令_问句", query: "现在几点了？", ok: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := p.Parse(tt.query)
			if ok != tt.ok {
				t.Fatalf("Parse(%q) ok = %v, 期望 %v", tt.query, ok, tt.ok)
			}
			if ok && got != tt.want {
				t.Fatalf("Parse(%q) = %+v, 期望 %+v", tt.query, got, tt.want)
			}
		})
	}
}

// 优先级：同一条 query 能同时命中多条规则时，
// 先注册的规则优先（播放歌曲X 必须优先于 播放X的歌）。
func TestParsePriority(t *testing.T) {
	p := NewParser()
	// "播放歌曲周杰伦的歌" 应按「播放歌曲+歌名」解析，Arg 为 "周杰伦的歌"。
	got, ok := p.Parse("播放歌曲周杰伦的歌")
	if !ok || got != (Command{Action: ActionPlay, Arg: "周杰伦的歌"}) {
		t.Fatalf("优先级用例失败: got %+v ok=%v", got, ok)
	}
}

// 运行时追加规则：新正则立即生效，且不影响默认规则。
func TestAddRule(t *testing.T) {
	p := NewParser()
	if _, ok := p.Parse("随机来点音乐"); ok {
		t.Fatal("追加前不应命中")
	}
	if err := p.AddRule(`随机来点(.+)`, ActionPlay, 1); err != nil {
		t.Fatalf("AddRule: %v", err)
	}
	got, ok := p.Parse("随机来点音乐会小品")
	if !ok || got != (Command{Action: ActionPlay, Arg: "音乐会小品"}) {
		t.Fatalf("追加后应命中: got %+v ok=%v", got, ok)
	}
	// 默认规则仍在
	if got, ok := p.Parse("暂停"); !ok || got.Action != ActionPause {
		t.Fatalf("默认规则被破坏: %+v ok=%v", got, ok)
	}
	// 非法正则报错
	if err := p.AddRule(`([`, ActionPlay, 1); err == nil {
		t.Fatal("非法正则应返回错误")
	}
}

// TestAddRuleAnchoring：AddRule 自动锚定首尾（注释承诺），未锚定 pattern
// 不得对长句做子串误匹配（回归：曾直接 Compile，`晴天|稻香` 会命中「随机晴天」）。
func TestAddRuleAnchoring(t *testing.T) {
	p := NewParser()
	if err := p.AddRule(`晴天|稻香`, ActionPlay, 0); err != nil {
		t.Fatalf("AddRule: %v", err)
	}
	if _, ok := p.Parse("随机晴天一下"); ok {
		t.Fatal("未锚定 pattern 不应子串误匹配长句")
	}
	if got, ok := p.Parse("晴天"); !ok || got != (Command{Action: ActionPlay}) {
		t.Fatalf("整句应命中: got %+v ok=%v", got, ok)
	}
	// 顶层含 | 的 pattern 锚定后仍按整体匹配
	if _, ok := p.Parse("稻香一下"); ok {
		t.Fatal("顶层 | 不应导致锚定失效")
	}
}

// TestAddRuleValidation：group 越界与 action 为空必须返回 error
// （0=无参；group 需落在 [0, 捕获组数]；action 空规则无法执行）。
func TestAddRuleValidation(t *testing.T) {
	p := NewParser()
	if err := p.AddRule(`测试\d+`, ActionSkip, -1); err == nil {
		t.Fatal("group 为负应返回错误")
	}
	if err := p.AddRule(`测试(\d+)`, ActionSkip, 2); err == nil {
		t.Fatal("group 超出捕获组数应返回错误")
	}
	if err := p.AddRule(`测试`, "", 0); err == nil {
		t.Fatal("action 为空应返回错误")
	}
	// 合法边界：group 恰等于捕获组数
	if err := p.AddRule(`测试(\d+)`, ActionSkip, 1); err != nil {
		t.Fatalf("group=1 应合法: %v", err)
	}
}

// 并发安全：AddRule 与 Parse 可并发调用不 panic。
func TestParserConcurrent(t *testing.T) {
	p := NewParser()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 200; i++ {
			_, _ = p.Parse("播放歌曲晴天")
		}
	}()
	for i := 0; i < 50; i++ {
		_ = p.AddRule(`测试\d+`, ActionSkip, 0)
	}
	<-done
}
