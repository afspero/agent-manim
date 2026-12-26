package sandbox

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/afspero/agent-manim/internal/config"
)

func TestBuildDockerRunArgs(t *testing.T) {
	runner := NewRunner(config.SandboxConfig{
		Image:     "agent-manim-sandbox:v1",
		CPUs:      "1.5",
		Memory:    "2g",
		PIDsLimit: 64,
	})

	args := runner.buildDockerRunArgs(
		"agent-manim-task1-s0-a1-abcd1234",
		"/tmp/work",
		QualityLow,
		"MainScene",
		RenderRequest{TaskID: "task_1", SceneIdx: 2, Attempt: 1},
		false,
	)

	joined := strings.Join(args, " ")
	mustContain := []string{
		"run --rm",
		"--name agent-manim-task1-s0-a1-abcd1234",
		"--network=none",
		"--cpus 1.5",
		"--memory 2g",
		"--memory-swap 2g",
		"--pids-limit 64",
		"--security-opt no-new-privileges",
		"--label managed-by=agent-manim",
		"-e XDG_CACHE_HOME=/tmp/.cache",
		"-v /tmp/work:/manim",
		"agent-manim-sandbox:v1",
		"manim -ql --media_dir /tmp/manim_media --disable_caching --progress_bar none scene.py",
		"MainScene",
	}
	for _, want := range mustContain {
		if !strings.Contains(joined, want) {
			t.Errorf("docker run 参数缺少 %q\n完整参数: %s", want, joined)
		}
	}

	probeArgs := runner.buildDockerRunArgs(
		"agent-manim-task1-s0-a1-abcd1234",
		"/tmp/work",
		QualityLow,
		"MainScene",
		RenderRequest{TaskID: "task_1", SceneIdx: 2, Attempt: 1, EnableLayoutProbe: true},
		true,
	)
	probeJoined := strings.Join(probeArgs, " ")
	wantProbeCmd := "python3 /manim/_manim_probe.py --report /manim/layout_report.json --export-dir /manim/media/videos -- -ql --media_dir /tmp/manim_media --disable_caching --progress_bar none scene.py MainScene"
	if !strings.Contains(probeJoined, wantProbeCmd) {
		t.Errorf("探针模式 docker run 参数缺少 %q\n完整参数: %s", wantProbeCmd, probeJoined)
	}
}

func TestTailBufferConcurrencyAndBound(t *testing.T) {
	tb := newTailBuffer(64)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				_, _ = tb.Write([]byte("0123456789abcdef"))
			}
		}()
	}
	wg.Wait()

	_, _ = tb.Write([]byte("TAIL_MARKER"))
	got := tb.String()
	if len(got) > 64 {
		t.Fatalf("tailBuffer 超出 64 字节上限: 实际=%d", len(got))
	}
	if !strings.HasSuffix(got, "TAIL_MARKER") {
		t.Fatalf("tailBuffer 应保留末尾内容，实际=%q", got)
	}
}

func TestFindOutputMP4SkipsPartialAndEmpty(t *testing.T) {
	dir := t.TempDir()
	partialDir := filepath.Join(dir, "media", "videos", "scene", "480p15", "partial_movie_files", "MainScene")
	finalDir := filepath.Join(dir, "media", "videos", "scene", "480p15")
	if err := os.MkdirAll(partialDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 写入分片视频（必须跳过）和空文件（必须跳过）
	if err := os.WriteFile(filepath.Join(partialDir, "part1.mp4"), []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}
	emptyMP4 := filepath.Join(finalDir, "MainScene.mp4")
	if err := os.WriteFile(emptyMP4, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := findOutputMP4(dir, "MainScene"); err == nil {
		t.Fatal("0 字节 MP4 与 partial_movie_files 不应被当作有效成品")
	}

	// 写入非空成品视频
	if err := os.WriteFile(emptyMP4, []byte("fake-mp4-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := findOutputMP4(dir, "MainScene")
	if err != nil {
		t.Fatalf("应找到有效 MP4，实际报错: %v", err)
	}
	if got != emptyMP4 {
		t.Errorf("findOutputMP4() = %q, 期望 %q", got, emptyMP4)
	}
}

func TestRenderRejectsUnsafeCodeBeforeDocker(t *testing.T) {
	runner := NewRunner(config.SandboxConfig{Image: "nonexistent-image"})
	_, err := runner.Render(context.Background(), RenderRequest{
		Code: "import os\nos.system('whoami')",
	})
	if !errors.Is(err, ErrUnsafeCode) {
		t.Fatalf("期望返回 ErrUnsafeCode，实际: %v", err)
	}
}

func TestRenderPreCanceledContext(t *testing.T) {
	runner := NewRunner(config.SandboxConfig{Image: "agent-manim-sandbox:v1"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	res, err := runner.Render(ctx, RenderRequest{
		Code: "from manim import *\nclass MainScene(Scene):\n    def construct(self):\n        pass",
	})
	if !errors.Is(err, ErrRenderCanceled) {
		t.Fatalf("已取消 ctx 应返回 ErrRenderCanceled，实际: %v", err)
	}
	if res == nil || !res.Canceled {
		t.Fatalf("期望 res.Canceled=true，实际: %+v", res)
	}
}

// TestHelperProcess 作为伪 Docker 子进程入口，用于在无 Docker 环境下确定性验证强杀、取消、报错与清理链路。
func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_SANDBOX_HELPER") != "1" {
		return
	}
	mode := os.Getenv("SANDBOX_HELPER_MODE")
	// os.Args 形如: [test.exe -test.run=TestHelperProcess -- <docker subcommand> ...]
	var dockerArgs []string
	for i, arg := range os.Args {
		if arg == "--" && i+1 < len(os.Args) {
			dockerArgs = os.Args[i+1:]
			break
		}
	}
	if len(dockerArgs) == 0 {
		os.Exit(2)
	}

	switch dockerArgs[0] {
	case "rm":
		os.Exit(0)
	case "ps":
		if mode == "orphans" {
			_, _ = os.Stdout.WriteString("cid111\ncid222\n")
		}
		os.Exit(0)
	case "run":
		switch mode {
		case "sleep":
			time.Sleep(10 * time.Second)
			os.Exit(0)
		case "fail_traceback":
			_, _ = os.Stderr.WriteString("Traceback (most recent call last):\n  File \"/manim/scene.py\", line 9, in construct\n    self.play(ShowCreation(Circle()))\nNameError: name 'ShowCreation' is not defined\n")
			os.Exit(1)
		case "probe_fail_layout":
			// 从 -v <workDir>:/manim 中解析工作目录，模拟生成 MP4 与 layout_report.json
			workDir := ""
			for i, arg := range dockerArgs {
				if arg == "-v" && i+1 < len(dockerArgs) {
					if hostDir, _, ok := strings.Cut(dockerArgs[i+1], ":/manim"); ok {
						workDir = hostDir
					}
					break
				}
			}
			if workDir != "" {
				mp4Dir := filepath.Join(workDir, "media", "videos", "scene", "480p15")
				_ = os.MkdirAll(mp4Dir, 0o755)
				_ = os.WriteFile(filepath.Join(mp4Dir, "MainScene.mp4"), []byte("fake-mp4"), 0o644)
				reportJSON := `{"scene_name":"MainScene","safe_x":6.8,"safe_y":3.7,"samples":2,"non_empty_samples":2,"max_visible_objects":2,"out_of_bounds":[{"time":1.0,"type":"Text","label":"超长标题","min_x":-7.6,"max_x":7.6,"min_y":2.8,"max_y":3.4,"overflow_edges":["left","right"]}],"overlaps":[],"empty_screen":false}`
				_ = os.WriteFile(filepath.Join(workDir, LayoutReportName), []byte(reportJSON), 0o644)
			}
			os.Exit(0)
		}
	}
	os.Exit(0)
}

func newFakeDockerRunner(mode string, removed *[]string, mu *sync.Mutex) *Runner {
	runner := NewRunner(config.SandboxConfig{
		Image:     "agent-manim-sandbox:v1",
		CPUs:      "1.5",
		Memory:    "2g",
		PIDsLimit: 64,
		QLTimeout: 5 * time.Second,
	})
	runner.cmdFn = func(ctx context.Context, _ string, args ...string) *exec.Cmd {
		if len(args) >= 3 && args[0] == "rm" && args[1] == "-f" && removed != nil {
			mu.Lock()
			*removed = append(*removed, args[2:]...)
			mu.Unlock()
		}
		cs := append([]string{"-test.run=TestHelperProcess", "--"}, args...)
		var cmd *exec.Cmd
		if ctx != nil {
			cmd = exec.CommandContext(ctx, os.Args[0], cs...)
		} else {
			cmd = exec.Command(os.Args[0], cs...)
		}
		cmd.Env = append(os.Environ(), "GO_WANT_SANDBOX_HELPER=1", "SANDBOX_HELPER_MODE="+mode)
		return cmd
	}
	return runner
}

func TestRenderTimeoutTriggersForceRemove(t *testing.T) {
	var (
		mu      sync.Mutex
		removed []string
	)
	runner := newFakeDockerRunner("sleep", &removed, &mu)

	res, err := runner.Render(context.Background(), RenderRequest{
		TaskID:  "unit-timeout",
		Code:    "from manim import *\nclass MainScene(Scene):\n    def construct(self):\n        pass",
		Timeout: 150 * time.Millisecond,
	})
	if !errors.Is(err, ErrRenderTimeout) {
		t.Fatalf("期望返回 ErrRenderTimeout，实际: %v", err)
	}
	if res == nil || !res.TimedOut {
		t.Fatalf("期望 res.TimedOut=true，实际: %+v", res)
	}
	if res.WorkDir != "" {
		t.Errorf("超时失败后应自动清理临时 WorkDir，实际仍为 %q", res.WorkDir)
	}

	mu.Lock()
	defer mu.Unlock()
	found := false
	for _, name := range removed {
		if name == res.ContainerName {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("超时后未对容器 %q 执行 docker rm -f，实际清理记录: %v", res.ContainerName, removed)
	}
}

func TestRenderCancelTriggersForceRemove(t *testing.T) {
	var (
		mu      sync.Mutex
		removed []string
	)
	runner := newFakeDockerRunner("sleep", &removed, &mu)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(120 * time.Millisecond)
		cancel()
	}()

	res, err := runner.Render(ctx, RenderRequest{
		TaskID:  "unit-cancel",
		Code:    "from manim import *\nclass MainScene(Scene):\n    def construct(self):\n        pass",
		Timeout: 5 * time.Second,
	})
	if !errors.Is(err, ErrRenderCanceled) {
		t.Fatalf("期望返回 ErrRenderCanceled，实际: %v", err)
	}
	if res == nil || !res.Canceled {
		t.Fatalf("期望 res.Canceled=true，实际: %+v", res)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(removed) == 0 {
		t.Fatal("上游取消后未触发 docker rm -f")
	}
}

func TestRenderFailedExitParsesTraceback(t *testing.T) {
	var (
		mu      sync.Mutex
		removed []string
	)
	runner := newFakeDockerRunner("fail_traceback", &removed, &mu)

	res, err := runner.Render(context.Background(), RenderRequest{
		TaskID: "unit-fail",
		Code:   "from manim import *\nclass MainScene(Scene):\n    def construct(self):\n        pass",
	})
	if !errors.Is(err, ErrRenderFailed) {
		t.Fatalf("期望返回 ErrRenderFailed，实际: %v", err)
	}
	if res == nil || res.ParsedError == nil {
		t.Fatalf("期望填充 ParsedError，实际: %+v", res)
	}
	if res.ParsedError.ExceptionType != "NameError" || res.ParsedError.LineNumber != 9 {
		t.Errorf("ParsedError 解析不符合预期: %+v", res.ParsedError)
	}
	if res.ParsedError.ManimAPI != "ShowCreation" {
		t.Errorf("期望提取 ManimAPI=ShowCreation，实际: %q", res.ParsedError.ManimAPI)
	}
}

func TestRenderWithLayoutProbeParsesAudit(t *testing.T) {
	var (
		mu      sync.Mutex
		removed []string
	)
	runner := newFakeDockerRunner("probe_fail_layout", &removed, &mu)

	res, err := runner.Render(context.Background(), RenderRequest{
		TaskID:            "unit-probe",
		Code:              "from manim import *\nclass MainScene(Scene):\n    def construct(self):\n        pass",
		Quality:           QualityLow,
		EnableLayoutProbe: true,
	})
	if err != nil {
		t.Fatalf("渲染本身应成功返回视频与审计报告，实际 err=%v", err)
	}
	defer func() { _ = res.Cleanup() }()

	if res.LayoutAudit == nil {
		t.Fatal("启用探针后期望填充 res.LayoutAudit，实际为 nil")
	}
	if res.LayoutAudit.Passed {
		t.Fatalf("模拟越界场景 LayoutAudit.Passed 应为 false: %+v", res.LayoutAudit)
	}
	if res.LayoutAudit.OutOfBoundsCount != 1 {
		t.Errorf("期望 OutOfBoundsCount=1，实际=%d", res.LayoutAudit.OutOfBoundsCount)
	}
	if !strings.Contains(res.LayoutAudit.Summary, "超长标题") {
		t.Errorf("LayoutAudit.Summary 应包含越界对象名称，实际=%q", res.LayoutAudit.Summary)
	}
}

func TestCleanupOrphans(t *testing.T) {
	var (
		mu      sync.Mutex
		removed []string
	)
	runner := newFakeDockerRunner("orphans", &removed, &mu)

	count, err := runner.CleanupOrphans(context.Background())
	if err != nil {
		t.Fatalf("CleanupOrphans 失败: %v", err)
	}
	if count != 2 {
		t.Fatalf("期望清理 2 个残留容器，实际: %d", count)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(removed) != 2 || removed[0] != "cid111" || removed[1] != "cid222" {
		t.Fatalf("期望 rm -f [cid111 cid222]，实际: %v", removed)
	}
}

// --- 以下为真实 Docker 沙箱集成测试（Docker 不可用时自动跳过） ---

func requireDockerSandbox(t *testing.T, image string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := exec.CommandContext(ctx, "docker", "image", "inspect", image).Run(); err != nil {
		t.Skipf("跳过 Docker 集成测试（守护进程不可达或缺少镜像 %s）: %v", image, err)
	}
}

func assertContainerAbsent(t *testing.T, containerName string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", "ps", "-aq", "--filter", "name=^/"+containerName+"$").CombinedOutput()
	if err != nil {
		t.Fatalf("检查残留容器失败: %v (%s)", err, string(out))
	}
	if remaining := strings.TrimSpace(string(out)); remaining != "" {
		t.Fatalf("发现残留容器 %s (ID=%s)，期望零残留", containerName, remaining)
	}
}

func TestDockerRenderInfiniteLoopTimeoutZeroOrphan(t *testing.T) {
	cfg := config.SandboxConfig{
		Image:     "agent-manim-sandbox:v1",
		CPUs:      "1.0",
		Memory:    "1g",
		PIDsLimit: 64,
		QLTimeout: 3 * time.Second,
	}
	requireDockerSandbox(t, cfg.Image)

	runner := NewRunner(cfg)
	code := `
from manim import *

class MainScene(Scene):
    def construct(self):
        while True:
            pass
`
	res, err := runner.Render(context.Background(), RenderRequest{
		TaskID:   "s2-timeout",
		SceneIdx: 0,
		Attempt:  1,
		Code:     code,
		Quality:  QualityLow,
		Timeout:  3 * time.Second,
	})
	if !errors.Is(err, ErrRenderTimeout) {
		t.Fatalf("死循环脚本期望返回 ErrRenderTimeout，实际 err=%v, res=%+v", err, res)
	}
	if res == nil || !res.TimedOut {
		t.Fatalf("期望 res.TimedOut=true，实际: %+v", res)
	}

	// 核心验收标准：超时强杀后 docker ps -a 零残留
	assertContainerAbsent(t, res.ContainerName)
}

func TestDockerRenderBrokenCodeReturnsCleanedTraceback(t *testing.T) {
	cfg := config.SandboxConfig{
		Image:     "agent-manim-sandbox:v1",
		CPUs:      "1.5",
		Memory:    "2g",
		PIDsLimit: 64,
		QLTimeout: 30 * time.Second,
	}
	requireDockerSandbox(t, cfg.Image)

	runner := NewRunner(cfg)
	code := `
from manim import *

class MainScene(Scene):
    def construct(self):
        bad = MathTex(r"x^2", font="Noto Sans CJK SC")
        self.play(Write(bad))
`
	res, err := runner.Render(context.Background(), RenderRequest{
		TaskID:   "s2-traceback",
		SceneIdx: 0,
		Attempt:  1,
		Code:     code,
		Quality:  QualityLow,
	})
	if !errors.Is(err, ErrRenderFailed) {
		t.Fatalf("错误脚本期望返回 ErrRenderFailed，实际 err=%v", err)
	}
	if res == nil || res.ParsedError == nil {
		t.Fatalf("期望返回清洗后的 ParsedError，实际: %+v", res)
	}
	if len([]rune(res.ParsedError.Summary)) > MaxErrorRunes {
		t.Errorf("ParsedError.Summary 超过 %d 字上限: %q", MaxErrorRunes, res.ParsedError.Summary)
	}
	if res.ParsedError.ExceptionType == "" {
		t.Errorf("期望解析出 ExceptionType，实际为空: %+v", res.ParsedError)
	}
	assertContainerAbsent(t, res.ContainerName)
}

func TestDockerRenderValidSceneProducesMP4(t *testing.T) {
	cfg := config.SandboxConfig{
		Image:     "agent-manim-sandbox:v1",
		CPUs:      "1.5",
		Memory:    "2g",
		PIDsLimit: 64,
		QLTimeout: 45 * time.Second,
	}
	requireDockerSandbox(t, cfg.Image)

	runner := NewRunner(cfg)
	code := `
from manim import *

class MainScene(Scene):
    def construct(self):
        title = Text("你好，S2 安全沙箱！", font="Noto Sans CJK SC", font_size=40)
        self.play(FadeIn(title), run_time=0.5)
        self.wait(0.2)
`
	res, err := runner.Render(context.Background(), RenderRequest{
		TaskID:            "s2-valid",
		SceneIdx:          0,
		Attempt:           1,
		Code:              code,
		Quality:           QualityLow,
		EnableLayoutProbe: true,
	})
	if err != nil {
		t.Fatalf("合法 Manim 脚本渲染失败: %v\n输出:\n%s", err, res.RawOutput)
	}
	defer func() {
		if cleanupErr := res.Cleanup(); cleanupErr != nil {
			t.Errorf("清理临时目录失败: %v", cleanupErr)
		}
	}()

	info, err := os.Stat(res.VideoPath)
	if err != nil || info.Size() == 0 {
		t.Fatalf("期望产出非空 MP4 文件，path=%q, err=%v", res.VideoPath, err)
	}
	if res.LayoutAudit == nil || !res.LayoutAudit.Passed {
		t.Fatalf("干净画面应通过 L2 几何布局审计，实际: %+v", res.LayoutAudit)
	}
	assertContainerAbsent(t, res.ContainerName)
}

func TestDockerRenderLayoutProbeDetectsOOBAndOverlap(t *testing.T) {
	cfg := config.SandboxConfig{
		Image:     "agent-manim-sandbox:v1",
		CPUs:      "1.5",
		Memory:    "2g",
		PIDsLimit: 64,
		QLTimeout: 45 * time.Second,
	}
	requireDockerSandbox(t, cfg.Image)

	runner := NewRunner(cfg)
	code := `
from manim import *

class MainScene(Scene):
    def construct(self):
        huge = Text("这是一段故意写得特别特别长以至于直接冲出画布左右安全区的超长标题文字", font="Noto Sans CJK SC", font_size=56)
        a = Text("重叠标签甲", font="Noto Sans CJK SC", font_size=42).move_to(ORIGIN)
        b = MathTex(r"E = mc^2", font_size=56).move_to(ORIGIN)
        self.play(FadeIn(huge), FadeIn(a), FadeIn(b), run_time=0.4)
        self.wait(0.2)
`
	res, err := runner.Render(context.Background(), RenderRequest{
		TaskID:            "s3-layout-bad",
		SceneIdx:          0,
		Attempt:           1,
		Code:              code,
		Quality:           QualityLow,
		EnableLayoutProbe: true,
	})
	if err != nil {
		t.Fatalf("脚本应渲染成功并交由 L2 探针拦截，实际 err=%v\n输出:\n%s", err, res.RawOutput)
	}
	defer func() { _ = res.Cleanup() }()

	if res.LayoutAudit == nil {
		t.Fatal("期望产出 LayoutAudit，实际为 nil")
	}
	if res.LayoutAudit.Passed {
		t.Fatalf("故意出界+重叠的脚本应被 L2 几何探针拦下，实际通过: %+v", res.LayoutAudit)
	}
	if res.LayoutAudit.OutOfBoundsCount == 0 {
		t.Errorf("期望检出至少 1 处画布越界，实际: %+v", res.LayoutAudit)
	}
	if res.LayoutAudit.OverlapCount == 0 {
		t.Errorf("期望检出至少 1 处文本/公式重叠，实际: %+v", res.LayoutAudit)
	}
	assertContainerAbsent(t, res.ContainerName)
}
