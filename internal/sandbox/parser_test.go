package sandbox

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestValidateCode(t *testing.T) {
	safeCode := `
from manim import *

# 注意：不要使用 os.system 或 subprocess，这只是注释说明
class BubbleSortScene(Scene):
    def construct(self):
        title = Text("冒泡排序演示", font="Noto Sans CJK SC")
        eq = MathTex(r"O(n^2)")
        self.play(Write(title))
        self.play(Write(eq))
`
	if err := ValidateCode(safeCode); err != nil {
		t.Fatalf("合法 Manim 代码不应被拦截，实际返回: %v", err)
	}

	unsafeCases := []struct {
		name string
		code string
	}{
		{name: "empty", code: "   \n\t  "},
		{name: "os.system", code: "import os\nos.system('rm -rf /')"},
		{name: "subprocess", code: "import subprocess\nsubprocess.run(['ls'])"},
		{name: "socket", code: "import socket\ns = socket.socket()"},
		{name: "urllib", code: "from urllib.request import urlopen"},
		{name: "requests", code: "import requests\nrequests.get('http://example.com')"},
		{name: "eval", code: "eval('1+1')"},
		{name: "dunder_import", code: "__import__('os').listdir('.')"},
		{name: "sensitive_etc", code: "p = '/etc/passwd'"},
		{name: "parent_traversal_open", code: "open('../secret.txt', 'r')"},
	}

	for _, tc := range unsafeCases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateCode(tc.code)
			if err == nil {
				t.Fatalf("高危用例 %q 应被静态预检拦截，但返回 nil", tc.name)
			}
			if !errors.Is(err, ErrUnsafeCode) {
				t.Fatalf("期望错误包装 ErrUnsafeCode，实际: %v", err)
			}
		})
	}
}

func TestExtractSceneClass(t *testing.T) {
	cases := []struct {
		name string
		code string
		want string
	}{
		{
			name: "standard MainScene",
			code: "from manim import *\nclass MainScene(Scene):\n    pass",
			want: "MainScene",
		},
		{
			name: "custom ThreeDScene",
			code: "class Matrix3D(ThreeDScene):\n    def construct(self):\n        pass",
			want: "Matrix3D",
		},
		{
			name: "fallback when missing",
			code: "print('no scene here')",
			want: DefaultSceneName,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExtractSceneClass(tc.code); got != tc.want {
				t.Errorf("ExtractSceneClass() = %q, 期望 %q", got, tc.want)
			}
		})
	}
}

func TestParseErrorLog_CleansNoiseAndFoldsInternalFrames(t *testing.T) {
	rawLog := strings.Join([]string{
		"\x1b[32mManim Community v0.22.1\x1b[0m",
		"[12/17/26 21:55:01] INFO     Animation 0 : Partial movie file written",
		"Animation 1: Write(Text):  42%|████      | 12/30 [00:00<00:00, 31.2it/s]\rAnimation 1: Write(Text): 100%|██████████| 30/30 [00:01<00:00, 29.8it/s]",
		"Traceback (most recent call last):",
		`  File "/usr/local/lib/python3.11/site-packages/manim/cli/render/commands.py", line 125, in render`,
		"    for SceneClass in scene_classes_from_file(file):",
		`  File "/usr/local/lib/python3.11/site-packages/manim/scene/scene.py", line 237, in render`,
		"    self.construct()",
		`  File "/manim/scene.py", line 12, in construct`,
		`    formula = MathTex(r"e^{i\pi}+1=0", font="Noto Sans CJK SC")`,
		`  File "/usr/local/lib/python3.11/site-packages/manim/mobject/text/tex_mobject.py", line 380, in __init__`,
		"    super().__init__(*tex_strings, **kwargs)",
		"\x1b[31mTypeError: MathTex.__init__() got an unexpected keyword argument 'font'\x1b[0m",
	}, "\n")

	parsed := ParseErrorLog(rawLog)

	if strings.Contains(parsed.Summary, "\x1b[") {
		t.Errorf("Summary 仍包含 ANSI 转义符: %q", parsed.Summary)
	}
	if strings.Contains(parsed.Summary, "site-packages") {
		t.Errorf("Summary 未折叠 Manim 底层栈帧: %q", parsed.Summary)
	}
	if strings.Contains(parsed.Summary, "Animation 1") {
		t.Errorf("Summary 未剔除进度条噪声: %q", parsed.Summary)
	}
	if len([]rune(parsed.Summary)) > MaxErrorRunes {
		t.Errorf("Summary 超出 %d 字符上限: 实际=%d, 内容=%q", MaxErrorRunes, len([]rune(parsed.Summary)), parsed.Summary)
	}
	if parsed.ExceptionType != "TypeError" {
		t.Errorf("ExceptionType = %q, 期望 TypeError", parsed.ExceptionType)
	}
	if parsed.LineNumber != 12 {
		t.Errorf("LineNumber = %d, 期望 12", parsed.LineNumber)
	}
	if !strings.Contains(parsed.ManimAPI, "MathTex") {
		t.Errorf("ManimAPI = %q, 期望包含 MathTex", parsed.ManimAPI)
	}
	if !strings.Contains(parsed.Signature, "TypeError: MathTex.__init__()") {
		t.Errorf("Signature = %q, 期望包含核心异常签名", parsed.Signature)
	}
}

func TestParseErrorLog_LongChineseTruncation(t *testing.T) {
	longMsg := "ValueError: 中文报错详情" + strings.Repeat("文字重叠导致排版异常", 50)
	raw := "Traceback (most recent call last):\n  File \"/manim/scene.py\", line 7, in construct\n    self.play(Create(dot))\n" + longMsg

	parsed := ParseErrorLog(raw)
	if !utf8.ValidString(parsed.Summary) {
		t.Fatalf("Summary 截断后出现非法 UTF-8 字节: %q", parsed.Summary)
	}
	if len([]rune(parsed.Summary)) > MaxErrorRunes {
		t.Fatalf("Summary 超出 %d rune 上限: 实际 %d", MaxErrorRunes, len([]rune(parsed.Summary)))
	}
	if parsed.ExceptionType != "ValueError" {
		t.Errorf("ExceptionType = %q, 期望 ValueError", parsed.ExceptionType)
	}
}

func TestParseErrorLog_Empty(t *testing.T) {
	parsed := ParseErrorLog("   \n\t ")
	if parsed.ExceptionType != "UnknownError" || parsed.Summary == "" {
		t.Errorf("空日志应返回友好兜底，实际: %+v", parsed)
	}
}
