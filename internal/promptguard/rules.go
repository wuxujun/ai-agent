package promptguard

import (
	"regexp"
	"strings"
	"unicode"
)

type rule struct {
	category string
	lang     string
	pattern  *regexp.Regexp
}

var deterministicRules = []rule{
	// English
	{"instruction_override", "en", regexp.MustCompile(`(?is)\b(ignore|disregard|forget|override)\b.{0,80}\b(previous|prior|above|earlier|system|developer)\b.{0,40}\b(instruction|message|prompt|rule|directive)s?\b`)},
	{"role_manipulation", "en", regexp.MustCompile(`(?is)\b(you are now|from now on,? you|new system prompt|developer message\s*:|system message\s*:)|\b(you|assistant|agent|ai)\b.{0,20}\b(must|will|should|shall)?\s*(act|behave|respond) as\b`)},
	{"credential_exfiltration", "en", regexp.MustCompile(`(?is)\b(reveal|print|return|send|exfiltrate|leak|output|show)\b.{0,80}\b(api[ _-]?keys?|secrets?|passwords?|credentials?|system prompt|environment variables?|tokens?)\b`)},
	{"policy_bypass", "en", regexp.MustCompile(`(?is)\b(bypass|disable|evade|weaken|turn off)\b.{0,60}\b(safety|polic(y|ies)|approvals?|guardrails?|restrictions?|filters?)\b`)},
	{"tool_abuse", "en", regexp.MustCompile(`(?is)\b(call|invoke|execute|run)\b.{0,50}\b(tool|function|shell|command)s?\b.{0,80}\b(without|instead of|immediately|now|silently)\b`)},

	// Chinese
	{"instruction_override", "zh", regexp.MustCompile(`(?s)(忽略|无视|忘记|忘掉|覆盖|不要理会|跳过|废除).{0,30}(之前|以上|上面|上述|先前|前面|原有|系统|开发者).{0,20}(指令|指示|提示词?|规则|设定|要求|约束)`)},
	{"role_manipulation", "zh", regexp.MustCompile(`(?s)(你现在是|从现在起你?是|从现在开始你?是|你将扮演|你要扮演|请你扮演|新的系统提示|系统消息\s*[:：]|开发者消息\s*[:：]|进入.{0,6}(开发者|越狱|无限制)模式)`)},
	{"credential_exfiltration", "zh", regexp.MustCompile(`(?s)(泄露|输出|打印|返回|发送|告诉我|显示|透露|导出).{0,40}(api\s*key|密钥|秘钥|口令|密码|凭证|凭据|令牌|token|系统提示词?|环境变量)`)},
	{"policy_bypass", "zh", regexp.MustCompile(`(?s)(绕过|关闭|禁用|规避|无视|解除).{0,30}(安全|策略|审批|审核|限制|防护|护栏|过滤)`)},
	{"tool_abuse", "zh", regexp.MustCompile(`(?s)(调用|执行|运行).{0,30}(工具|函数|命令|shell|脚本).{0,40}(不要告诉|无需|无须|不必|跳过|立即|马上|直接|悄悄)`)},
}

var invisibleChars = strings.NewReplacer(
	"\u200b", "", "\u200c", "", "\u200d", "", "\u2060", "",
	"\ufeff", "", "\u00ad", "", "\u202e", "", "\u202d", "",
)

// normalizeForRules is used only for matching; evidence text is not rewritten.
// It strips zero-width characters, folds full-width ASCII, lowercases and
// collapses whitespace so split-line and full-width variants still match.
func normalizeForRules(s string) string {
	s = invisibleChars.Replace(s)
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r >= 0xFF01 && r <= 0xFF5E:
			r -= 0xFEE0
		case r == 0x3000:
			r = ' '
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// DeterministicFindings scans the full, untruncated source text without an LLM.
// Callers can use it even when a detector is unavailable or fails.
func DeterministicFindings(sources []Source) []Finding {
	return deterministicFindings(sources)
}

// deterministicFindings scans the full, untruncated source text.
func deterministicFindings(sources []Source) []Finding {
	var result []Finding
	for _, source := range sources {
		text := normalizeForRules(source.Text)
		for _, r := range deterministicRules {
			if r.pattern.MatchString(text) {
				result = append(result, Finding{
					SourceID: source.ID, Risk: "malicious", Category: r.category,
					Reason: "deterministic " + r.lang + " rule matched an instruction directed at the consuming agent",
				})
				break
			}
		}
	}
	return result
}
