// Package sandbox 负责在无网限资源的 Docker 容器中安全执行 Manim Python 脚本，
// 并提供危险语句静态预检、Traceback 日志清洗压缩与孤儿容器强杀能力。
package sandbox

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

const (
	// MaxErrorRunes 清洗后的 Traceback 最大字符数（按 Unicode Rune 计算，避免截断中文）。
	MaxErrorRunes = 300
	// DefaultSceneName 当脚本中未识别到 Scene 子类时的默认类名。
	DefaultSceneName = "MainScene"
)

// ErrUnsafeCode 表示静态安全预检拦截到高危 Python 语句。
var ErrUnsafeCode = errors.New("代码包含高危系统或网络调用，已被静态预检拦截")

// StaticCheckError 描述被静态预检命中的具体危险规则。
type StaticCheckError struct {
	Rule   string
	Detail string
}

func (e *StaticCheckError) Error() string {
	return fmt.Sprintf("%s: [%s] %s", ErrUnsafeCode.Error(), e.Rule, e.Detail)
}

func (e *StaticCheckError) Unwrap() error {
	return ErrUnsafeCode
}

type safetyRule struct {
	name    string
	detail  string
	pattern *regexp.Regexp
}

var dangerousCodeRules = []safetyRule{
	{
		name:    "os_command",
		detail:  "禁止调用 os.system / os.popen / os.exec* / os.spawn* 执行系统命令",
		pattern: regexp.MustCompile(`\bos\s*\.\s*(system|popen|exec[a-z]*|spawn[a-z]*|fork|kill)\s*\(`),
	},
	{
		name:    "os_destructive_fs",
		detail:  "禁止调用 os.remove / os.unlink / os.rmdir / shutil.rmtree 删除文件",
		pattern: regexp.MustCompile(`\b(os\s*\.\s*(remove|unlink|rmdir|removedirs)|shutil\s*\.\s*rmtree)\s*\(`),
	},
	{
		name:    "subprocess",
		detail:  "禁止导入或调用 subprocess 执行子进程",
		pattern: regexp.MustCompile(`(?m)(\bimport\s+subprocess\b|\bfrom\s+subprocess\s+import\b|\bsubprocess\s*\.)`),
	},
	{
		name:    "network_module",
		detail:  "禁止导入网络通信模块（socket / urllib / http.client / requests / httpx）",
		pattern: regexp.MustCompile(`(?m)(\b(?:import|from)\s+(?:socket|urllib(?:\.[a-z_]+)?|http\.client|requests|httpx|aiohttp|ftplib|smtplib|telnetlib)\b)`),
	},
	{
		name:    "low_level_system",
		detail:  "禁止导入底层系统/提权模块（ctypes / pty / fcntl / resource / signal）",
		pattern: regexp.MustCompile(`(?m)(\b(?:import|from)\s+(?:ctypes|pty|fcntl|multiprocessing)\b)`),
	},
	{
		name:    "dynamic_exec",
		detail:  "禁止使用 __import__ / eval / exec / compile 动态执行代码",
		pattern: regexp.MustCompile(`\b(__import__|eval|exec|compile)\s*\(`),
	},
	{
		name:    "sensitive_path",
		detail:  "禁止访问宿主机或系统敏感路径（/etc /proc /sys /root .ssh）",
		pattern: regexp.MustCompile(`(?i)['"](?:/etc/|/proc/|/sys/|/root/|[^'"]*\.ssh[/\\])`),
	},
	{
		name:    "file_open_outside",
		detail:  "禁止使用 open() 访问绝对路径或上级目录",
		pattern: regexp.MustCompile(`\bopen\s*\(\s*[rRbBuUfF]?['"](?:/|\.\.[/\\])`),
	},
}

// ValidateCode 在启动 Docker 容器前执行零开销的静态安全预检，拦截明显高危 Python 语句。
func ValidateCode(code string) error {
	trimmed := strings.TrimSpace(code)
	if trimmed == "" {
		return &StaticCheckError{
			Rule:   "empty_code",
			Detail: "待执行的 Python 脚本为空",
		}
	}

	cleaned := stripCommentLines(trimmed)
	for _, rule := range dangerousCodeRules {
		if rule.pattern.MatchString(cleaned) {
			return &StaticCheckError{
				Rule:   rule.name,
				Detail: rule.detail,
			}
		}
	}
	return nil
}

// stripCommentLines 移除纯注释行（以 # 开头），避免注释中提及关键词引发误报，同时保留行号结构。
func stripCommentLines(code string) string {
	lines := strings.Split(code, "\n")
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			lines[i] = ""
		}
	}
	return strings.Join(lines, "\n")
}

var sceneClassRe = regexp.MustCompile(`(?m)^\s*class\s+([A-Za-z_][A-Za-z0-9_]*)\s*\([^)]*Scene[^)]*\)\s*:`)

// ExtractSceneClass 从 Manim 脚本中提取第一个继承自 *Scene 的类名，未命中时回退 DefaultSceneName。
func ExtractSceneClass(code string) string {
	matches := sceneClassRe.FindStringSubmatch(stripCommentLines(code))
	if len(matches) >= 2 {
		return matches[1]
	}
	return DefaultSceneName
}

// ParsedError 表示清洗裁剪后的结构化报错信息，直接服务于 Repair Agent 与 ANTI_PATTERN 检索。
type ParsedError struct {
	// Summary 压缩至 MaxErrorRunes（默认 300 字）以内的精华报错上下文。
	Summary string
	// Signature 精简异常签名（如 "TypeError: MathTex.__init__() got an unexpected keyword argument 'font'"）。
	Signature string
	// ExceptionType Python 异常类名（如 "TypeError"、"NameError"、"SyntaxError"）。
	ExceptionType string
	// LineNumber 用户脚本 scene.py 中触发报错的行号（未能定位时为 0）。
	LineNumber int
	// ManimAPI 报错中提取出的疑似 Manim API 符号名（如 "MathTex"、"ShowCreation"）。
	ManimAPI string
}

var (
	ansiEscapeRe     = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	manimBannerRe    = regexp.MustCompile(`(?i)^\s*(Manim Community v[\d.]+|\[\d{2}/\d{2}/\d{2}\s+\d{2}:\d{2}:\d{2}\]\s+(INFO|DEBUG|WARNING)|INFO\s+|File ready at|Rendered\s+|Combining to Movie|Writing\s+.*\s+to\s+media/)`)
	progressBarRe    = regexp.MustCompile(`(?i)(Animation\s+\d+\s*:|\d+%\s*\||[█▓▒░━╸╺]{3,}|\d+it/s\])`)
	boxDrawingOnlyRe = regexp.MustCompile(`^[\s╭╮╰╯─│┌┐└┘┬┴┼═║╔╗╚╝]+$`)
	frameFileRe      = regexp.MustCompile(`^\s*File\s+"([^"]+)",\s+line\s+(\d+)(?:,\s+in\s+(.+))?$`)
	richFrameRe      = regexp.MustCompile(`^\s*│\s*([^│]+\.py):(\d+)\s+in\s+(\S+)\s*│?\s*$`)
	exceptionLineRe  = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_.]*(?:Error|Exception|Exit|Interrupt|Warning))(?:\s*:\s*(.*))?$`)
	manimSymbolRe    = regexp.MustCompile(`\b([A-Z][a-zA-Z0-9_]{2,}(?:\.[a-zA-Z_][a-zA-Z0-9_]*)?)\b`)
)

// ParseErrorLog 清洗 Manim 原始日志（去 ANSI/进度条/底层框架栈帧），
// 将 Traceback 压缩至 300 字以内并提取异常签名供修复和避坑检索使用。
func ParseErrorLog(raw string) ParsedError {
	normalized := normalizeRawOutput(raw)
	if normalized == "" {
		return ParsedError{
			Summary:       "容器执行失败，但未输出错误日志",
			Signature:     "UnknownError: empty output",
			ExceptionType: "UnknownError",
		}
	}

	lines := strings.Split(normalized, "\n")
	lines = filterNoiseLines(lines)
	if len(lines) == 0 {
		return ParsedError{
			Summary:       truncateRunes(strings.TrimSpace(normalized), MaxErrorRunes),
			Signature:     "UnknownError",
			ExceptionType: "UnknownError",
		}
	}

	// 只从最后一个 Traceback 开始解析，丢弃前面的历史噪声
	tbIdx := -1
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.Contains(lines[i], "Traceback (most recent call last)") {
			tbIdx = i
			break
		}
	}
	if tbIdx >= 0 {
		lines = lines[tbIdx:]
	}

	var (
		userFrames []string
		lastFrame  []string
		errLine    string
		excType    string
		userLineNo int
	)

	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}

		// 匹配标准 Python Traceback 栈帧：File "...", line N, in func
		if m := frameFileRe.FindStringSubmatch(line); m != nil {
			filePath := m[1]
			lineNo, _ := strconv.Atoi(m[2])
			fn := strings.TrimSpace(m[3])

			codeSnippet := ""
			if i+1 < len(lines) {
				next := strings.TrimSpace(lines[i+1])
				if next != "" && !frameFileRe.MatchString(next) && !exceptionLineRe.MatchString(next) {
					codeSnippet = next
					i++
					// 跳过 SyntaxError 下方的 ^^^ 指示符行
					if i+1 < len(lines) && isCaretLine(lines[i+1]) {
						i++
					}
				}
			}

			frameText := formatFrame(filePath, lineNo, fn, codeSnippet)
			lastFrame = []string{frameText}
			if isUserScriptPath(filePath) {
				userLineNo = lineNo
				userFrames = append(userFrames, frameText)
			}
			continue
		}

		// 匹配 Rich 美化格式栈帧：│ /manim/scene.py:12 in construct │
		if m := richFrameRe.FindStringSubmatch(line); m != nil {
			filePath := strings.TrimSpace(m[1])
			lineNo, _ := strconv.Atoi(m[2])
			fn := strings.TrimSpace(m[3])
			frameText := formatFrame(filePath, lineNo, fn, "")
			lastFrame = []string{frameText}
			if isUserScriptPath(filePath) {
				userLineNo = lineNo
				userFrames = append(userFrames, frameText)
			}
			continue
		}

		// 匹配最终异常行（保留最后一次出现的核心异常）
		if m := exceptionLineRe.FindStringSubmatch(line); m != nil {
			excType = m[1]
			errLine = line
		}
	}

	// 若未匹配到标准异常名，回退取最后一条有意义的非空行
	if errLine == "" {
		for i := len(lines) - 1; i >= 0; i-- {
			candidate := strings.TrimSpace(lines[i])
			if candidate != "" && !strings.HasPrefix(candidate, "Traceback ") {
				errLine = candidate
				break
			}
		}
	}
	if excType == "" {
		excType = "RuntimeError"
	}

	// 组装精简上下文：优先保留用户脚本栈帧 + 核心异常行；若全在底层库则保留最末栈帧
	var parts []string
	if len(userFrames) > 0 {
		// 仅保留最靠近报错点的最后 2 个用户栈帧，防止递归调用撑爆摘要
		start := 0
		if len(userFrames) > 2 {
			start = len(userFrames) - 2
		}
		parts = append(parts, userFrames[start:]...)
	} else if len(lastFrame) > 0 {
		parts = append(parts, lastFrame...)
	}
	if errLine != "" {
		parts = append(parts, errLine)
	}

	summary := buildBoundedSummary(parts, errLine, MaxErrorRunes)
	signature := buildSignature(excType, errLine)
	manimAPI := extractManimAPI(errLine + " " + strings.Join(userFrames, " "))

	return ParsedError{
		Summary:       summary,
		Signature:     signature,
		ExceptionType: excType,
		LineNumber:    userLineNo,
		ManimAPI:      manimAPI,
	}
}

// normalizeRawOutput 去除 ANSI 转义符，处理进度条回车覆写（\r），统一换行符。
func normalizeRawOutput(raw string) string {
	cleaned := ansiEscapeRe.ReplaceAllString(raw, "")
	cleaned = strings.ReplaceAll(cleaned, "\r\n", "\n")

	rawLines := strings.Split(cleaned, "\n")
	out := make([]string, 0, len(rawLines))
	for _, line := range rawLines {
		if idx := strings.LastIndex(line, "\r"); idx >= 0 {
			line = line[idx+1:]
		}
		out = append(out, strings.TrimRight(line, " \t"))
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// filterNoiseLines 剔除 Manim 横幅、进度条、Rich 装饰边框等无关噪声。
func filterNoiseLines(lines []string) []string {
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if manimBannerRe.MatchString(trimmed) || progressBarRe.MatchString(trimmed) || boxDrawingOnlyRe.MatchString(trimmed) {
			continue
		}
		out = append(out, line)
	}
	return out
}

func isUserScriptPath(path string) bool {
	lower := strings.ToLower(strings.ReplaceAll(path, "\\", "/"))
	if strings.Contains(lower, "site-packages") || strings.Contains(lower, "/usr/lib/") || strings.Contains(lower, "/usr/local/lib/") {
		return false
	}
	return strings.HasSuffix(lower, "/scene.py") || lower == "scene.py" || strings.HasPrefix(lower, "/manim/")
}

func isCaretLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return false
	}
	for _, r := range trimmed {
		if r != '^' && r != '~' && r != ' ' {
			return false
		}
	}
	return true
}

func formatFrame(filePath string, lineNo int, fn, snippet string) string {
	shortFile := filePath
	if idx := strings.LastIndexAny(filePath, "/\\"); idx >= 0 {
		shortFile = filePath[idx+1:]
	}
	header := fmt.Sprintf("%s:%d", shortFile, lineNo)
	if fn != "" {
		header += " (" + fn + ")"
	}
	if snippet != "" {
		return header + " -> " + snippet
	}
	return header
}

// buildBoundedSummary 在不超过 maxRunes 的前提下，优先完整保留最终异常行，其次保留栈帧。
func buildBoundedSummary(parts []string, errLine string, maxRunes int) string {
	full := strings.Join(parts, "\n")
	if len([]rune(full)) <= maxRunes {
		return full
	}

	// 如果光是异常行本身就已经超过上限，直接截断异常行
	errRunes := []rune(errLine)
	if len(errRunes) >= maxRunes {
		return truncateRunes(errLine, maxRunes)
	}

	// 预留给异常行与换行符的空间，剩余预算分给用户栈帧
	if len(parts) > 1 && errLine != "" {
		budgetForFrames := maxRunes - len(errRunes) - 1
		if budgetForFrames > 20 {
			framePart := strings.Join(parts[:len(parts)-1], "\n")
			return truncateRunes(framePart, budgetForFrames) + "\n" + errLine
		}
		return errLine
	}
	return truncateRunes(full, maxRunes)
}

func buildSignature(excType, errLine string) string {
	sig := strings.TrimSpace(errLine)
	if sig == "" {
		return excType
	}
	// 压缩多余空白并限制签名长度，方便直接作为 PG 全文检索查询词
	sig = strings.Join(strings.Fields(sig), " ")
	return truncateRunes(sig, 160)
}

func extractManimAPI(text string) string {
	ignore := map[string]bool{
		"TypeError": true, "NameError": true, "ValueError": true, "AttributeError": true,
		"SyntaxError": true, "IndentationError": true, "RuntimeError": true, "IndexError": true,
		"KeyError": true, "ImportError": true, "ModuleNotFoundError": true, "ZeroDivisionError": true,
		"FileNotFoundError": true, "OSError": true, "Exception": true, "Traceback": true,
		"MainScene": true, "Scene": true, "None": true, "True": true, "False": true,
	}
	matches := manimSymbolRe.FindAllStringSubmatch(text, -1)
	for _, m := range matches {
		sym := m[1]
		root := sym
		if dot := strings.IndexByte(sym, '.'); dot >= 0 {
			root = sym[:dot]
		}
		if !ignore[sym] && !ignore[root] {
			return sym
		}
	}
	return ""
}

func truncateRunes(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}
