// Package voice 实现语音指令入口：轮询小爱对话记录 API、
// 解析用户 query 为结构化指令。
//
// 本包不直接依赖 mina：token/cookie 经 TokenProvider 注入，
// 对话拉取层经 Fetcher 抽象（测试用 httptest 桩），接线在 Task 15/16。
// 禁止真实网络调用出现在测试中。
package voice

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// Command 是解析后的语音指令。Arg 仅对 play（歌名/歌手名）与
// volume_set（0-100 数字字符串）有意义。
type Command struct {
	// Action 取值：play/pause/resume/skip/volume_up/volume_down/volume_set。
	Action string
	// Arg 是正则第一个捕获组（歌名、歌手名或音量值）。
	Arg string
}

// 动作常量（对齐 plan Task 14）。
const (
	ActionPlay       = "play"
	ActionPause      = "pause"
	ActionResume     = "resume"
	ActionSkip       = "skip"
	ActionVolumeUp   = "volume_up"
	ActionVolumeDown = "volume_down"
	ActionVolumeSet  = "volume_set"
)

// rule 是一条指令规则：正则 + 命中后的动作 + 取 Arg 的捕获组序号
// （0 表示无参数，如 暂停/下一首）。
type rule struct {
	re     *regexp.Regexp
	action string
	group  int
}

// Parser 把用户 query 解析为 Command。默认规则集可经 AddRule
// 运行时追加（可配置扩展）；AddRule 与 Parse 并发安全。
type Parser struct {
	mu    sync.RWMutex
	rules []rule
}

// 默认正则集：顺序即优先级，「播放歌曲X」必须先于「播放X的歌」。
func defaultRules() []rule {
	return []rule{
		{regexp.MustCompile(`^播放歌曲(.+)$`), ActionPlay, 1},
		{regexp.MustCompile(`^播放(.+)的歌$`), ActionPlay, 1}, // Arg=歌手名
		{regexp.MustCompile(`^来一首(.+)$`), ActionPlay, 1},  // Arg=歌名
		{regexp.MustCompile(`^暂停$`), ActionPause, 0},
		{regexp.MustCompile(`^继续$`), ActionResume, 0},
		{regexp.MustCompile(`^下一首$`), ActionSkip, 0},
		{regexp.MustCompile(`^音量\s*(?:调大|调小|(\d+))\s*$`), "", 0}, // action 按 MatchString 分流
	}
}

// NewParser 构造带默认规则集的解析器。
func NewParser() *Parser {
	return &Parser{rules: defaultRules()}
}

// AddRule 追加一条规则：pattern 为正则（自动锚定首尾为 ^(?:pattern)$，
// 未锚定 pattern 不会做子串误匹配），action 为动作常量（不得为空），
// group 为取 Arg 的捕获组序号（0=无参，需落在 [0, 捕获组数]）。
// 追加后立即生效。
func (p *Parser) AddRule(pattern, action string, group int) error {
	if action == "" {
		return fmt.Errorf("voice: 追加规则 %q: action 不能为空", pattern)
	}
	// 自动锚定首尾：(?:…) 包住顶层 |，避免 `a|b` 锚定退化为只锚 a。
	re, err := regexp.Compile(`^(?:` + pattern + `)$`)
	if err != nil {
		return fmt.Errorf("voice: 追加规则 %q: %w", pattern, err)
	}
	// group 越界校验：FindStringSubmatch 结果长度 = 捕获组数+1。
	if group < 0 || group > re.NumSubexp() {
		return fmt.Errorf("voice: 追加规则 %q: group %d 越界（捕获组数 %d）", pattern, group, re.NumSubexp())
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rules = append(p.rules, rule{re: re, action: action, group: group})
	return nil
}

// punct 是 query 首尾需要剥离的空白与常见中英文标点。
const punct = " 	\r\n，。！？；：、,!?;:~～…—"

// CleanQuery 归一化 query：去首尾空白与常见中文/英文标点，
// 中间标点保留（歌名可能含《》等）。规则匹配前统一走这里。
func CleanQuery(query string) string {
	return strings.Trim(strings.TrimSpace(query), punct)
}

// Parse 尝试把 query 解析为 Command；未命中返回 (零值, false)。
func (p *Parser) Parse(query string) (Command, bool) {
	q := CleanQuery(query)
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, r := range p.rules {
		if m := r.re.FindStringSubmatch(q); m != nil {
			// 音量规则特殊分流：调大/调小/数字 三种动作共用一条正则。
			if r.action == "" {
				switch {
				case strings.Contains(q, "调大"):
					return Command{Action: ActionVolumeUp}, true
				case strings.Contains(q, "调小"):
					return Command{Action: ActionVolumeDown}, true
				case m[1] != "":
					// 音量责任边界：Parse 负责把数值夹紧到 0-100，
					// 下游执行引擎可直接使用，无需再校验范围。
					n, err := strconv.Atoi(m[1])
					if err != nil {
						continue
					}
					if n < 0 {
						n = 0
					} else if n > 100 {
						n = 100
					}
					return Command{Action: ActionVolumeSet, Arg: strconv.Itoa(n)}, true
				}
				continue
			}
			arg := ""
			if r.group > 0 && r.group < len(m) {
				arg = strings.Trim(strings.TrimSpace(m[r.group]), punct)
			}
			return Command{Action: r.action, Arg: arg}, true
		}
	}
	return Command{}, false
}
