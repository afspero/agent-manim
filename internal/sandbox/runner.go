package sandbox

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/afspero/agent-manim/internal/config"
)

const (
	// ManagedLabelKey / ManagedLabelValue 用于标记所有由本平台拉起的沙箱容器，便于定时 GC 回收孤儿容器。
	ManagedLabelKey   = "managed-by"
	ManagedLabelValue = "agent-manim"

	// maxOutputBytes 单次容器日志捕获上限（保留末尾 256 KiB），既防无限 print 打爆内存，又确保末尾 Traceback 不丢失。
	maxOutputBytes = 256 * 1024
	// forceRemoveTimeout 强杀清理容器时的独立超时（与已取消的业务 ctx 解耦）。
	forceRemoveTimeout = 10 * time.Second
)

// Quality 定义 Manim 渲染画质档位。
type Quality string

const (
	// QualityLow 对应 Manim -ql（480p 15fps），用于快速校验与短环自修复。
	QualityLow Quality = "ql"
	// QualityHigh 对应 Manim -qh（1080p 60fps），用于最终高清交付渲染。
	QualityHigh Quality = "qh"
)

var (
	// ErrRenderTimeout 表示容器执行超过配置时限，已触发强制销毁。
	ErrRenderTimeout = errors.New("沙箱渲染超时，已强杀容器")
	// ErrRenderCanceled 表示上游取消了任务上下文，已触发强制销毁。
	ErrRenderCanceled = errors.New("沙箱渲染已取消，已强杀容器")
	// ErrRenderFailed 表示容器以非零退出码结束（通常是 Python/Manim 脚本报错）。
	ErrRenderFailed = errors.New("沙箱渲染失败")
	// ErrVideoNotFound 表示容器退出码为 0，但未产出有效的非空 MP4 文件。
	ErrVideoNotFound = errors.New("容器退出成功，但未找到有效的输出 MP4 文件")
)

// RenderRequest 描述单次沙箱渲染任务的输入参数。
type RenderRequest struct {
	TaskID            string
	SceneIdx          int
	Attempt           int
	Code              string
	SceneName         string        // 可选：留空时自动从 Code 中提取 Scene 子类名
	Quality           Quality       // 可选：默认 QualityLow (-ql)
	Timeout           time.Duration // 可选：<=0 时按 Quality 自动取 SandboxConfig.QLTimeout / QHTimeout
	WorkDir           string        // 可选：留空时自动在系统临时目录创建隔离目录
	EnableLayoutProbe bool          // 可选：仅在 QualityLow (-ql) 下启用 L2 几何布局探针
}

// RenderResult 描述单次沙箱渲染的结果与产物信息。
type RenderResult struct {
	VideoPath     string
	WorkDir       string
	ContainerName string
	ExitCode      int
	TimedOut      bool
	Canceled      bool
	Duration      time.Duration
	RawOutput     string
	ParsedError   *ParsedError
	LayoutAudit   *LayoutAuditResult

	ownWorkDir bool
}

// Cleanup 删除沙箱自动创建的临时工作目录；若是调用方显式传入的 WorkDir 则不删除。
func (r *RenderResult) Cleanup() error {
	if r == nil || !r.ownWorkDir || r.WorkDir == "" {
		return nil
	}
	err := os.RemoveAll(r.WorkDir)
	r.WorkDir = ""
	return err
}

// Runner 封装基于 Docker CLI 的无网限资源沙箱执行器。
type Runner struct {
	cfg       config.SandboxConfig
	dockerBin string
	cmdFn     func(ctx context.Context, name string, args ...string) *exec.Cmd
}

// NewRunner 使用配置创建 Docker 沙箱执行器。
func NewRunner(cfg config.SandboxConfig) *Runner {
	return &Runner{
		cfg:       cfg,
		dockerBin: "docker",
	}
}

func (r *Runner) newCommand(ctx context.Context, args ...string) *exec.Cmd {
	if r.cmdFn != nil {
		return r.cmdFn(ctx, r.dockerBin, args...)
	}
	if ctx != nil {
		return exec.CommandContext(ctx, r.dockerBin, args...)
	}
	return exec.Command(r.dockerBin, args...)
}

// Render 执行完整单次沙箱渲染流程：静态预检 -> 独立目录写脚本 -> 启动受限容器 -> 监听超时/取消强杀 -> 产物或报错回收。
func (r *Runner) Render(ctx context.Context, req RenderRequest) (*RenderResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	// 1. 进容器前先做零开销静态安全预检
	if err := ValidateCode(req.Code); err != nil {
		return nil, err
	}

	// 2. 确定画质、超时与目标 Scene 类名
	quality := req.Quality
	if quality == "" {
		quality = QualityLow
	}
	if quality != QualityLow && quality != QualityHigh {
		return nil, fmt.Errorf("不支持的渲染画质档位: %q", quality)
	}

	timeout := req.Timeout
	if timeout <= 0 {
		if quality == QualityHigh {
			timeout = r.cfg.QHTimeout
		} else {
			timeout = r.cfg.QLTimeout
		}
	}
	if timeout <= 0 {
		timeout = 45 * time.Second
	}

	sceneName := strings.TrimSpace(req.SceneName)
	if sceneName == "" {
		sceneName = ExtractSceneClass(req.Code)
	}

	// 3. 准备独立临时工作区并写入 scene.py
	workDir := req.WorkDir
	ownWorkDir := false
	if workDir == "" {
		var err error
		workDir, err = os.MkdirTemp("", "agent-manim-sandbox-*")
		if err != nil {
			return nil, fmt.Errorf("创建沙箱临时目录失败: %w", err)
		}
		ownWorkDir = true
	}

	absWorkDir, err := filepath.Abs(workDir)
	if err != nil {
		if ownWorkDir {
			_ = os.RemoveAll(workDir)
		}
		return nil, fmt.Errorf("解析工作目录绝对路径失败: %w", err)
	}

	scriptPath := filepath.Join(absWorkDir, "scene.py")
	if err := os.WriteFile(scriptPath, []byte(req.Code), 0o644); err != nil {
		if ownWorkDir {
			_ = os.RemoveAll(absWorkDir)
		}
		return nil, fmt.Errorf("写入 scene.py 失败: %w", err)
	}

	useProbe := req.EnableLayoutProbe && quality == QualityLow
	if useProbe {
		if _, err := WriteProbeScript(absWorkDir); err != nil {
			if ownWorkDir {
				_ = os.RemoveAll(absWorkDir)
			}
			return nil, err
		}
	}

	containerName := buildContainerName(req.TaskID, req.SceneIdx, req.Attempt)
	args := r.buildDockerRunArgs(containerName, absWorkDir, quality, sceneName, req, useProbe)

	result := &RenderResult{
		WorkDir:       absWorkDir,
		ContainerName: containerName,
		ExitCode:      -1,
		ownWorkDir:    ownWorkDir,
	}

	// 若本次未能成功产出视频，自动回收自建临时目录，避免宿主机 /tmp 残留垃圾
	keepWorkDir := false
	defer func() {
		if !keepWorkDir && ownWorkDir {
			_ = result.Cleanup()
		}
	}()

	// 4. 启动一次性无网限资源容器并监听超时 / 上游取消
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// 若在启动前上下文已取消，直接返回不拉起容器
	if err := runCtx.Err(); err != nil {
		result.Canceled = ctx.Err() != nil
		result.TimedOut = !result.Canceled && errors.Is(err, context.DeadlineExceeded)
		if result.Canceled {
			return result, fmt.Errorf("%w: %v", ErrRenderCanceled, err)
		}
		return result, fmt.Errorf("%w: %v", ErrRenderTimeout, err)
	}

	outBuf := newTailBuffer(maxOutputBytes)
	cmd := r.newCommand(nil, args...)
	cmd.Stdout = outBuf
	cmd.Stderr = outBuf

	start := time.Now()
	if err := cmd.Start(); err != nil {
		return result, fmt.Errorf("启动 Docker 沙箱进程失败: %w", err)
	}

	// 无论正常结束、报错、超时还是取消，退出 Render 前同步确保容器被彻底销毁，实现零残留
	defer r.forceRemoveContainer(containerName)

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	var waitErr error
	select {
	case waitErr = <-waitCh:
		result.Duration = time.Since(start)
	case <-runCtx.Done():
		result.Duration = time.Since(start)
		if ctx.Err() != nil {
			result.Canceled = true
		} else {
			result.TimedOut = true
		}

		// 关键：必须直接向 Docker Daemon 下发 rm -f 强杀容器，不能只杀本地 docker CLI 进程
		r.forceRemoveContainer(containerName)
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}

		// 等待后台 Wait 协程收敛，防止 goroutine 泄漏
		select {
		case <-waitCh:
		case <-time.After(5 * time.Second):
		}

		result.RawOutput = outBuf.String()
		if result.Canceled {
			return result, fmt.Errorf("%w (容器=%s, 耗时=%s)", ErrRenderCanceled, containerName, result.Duration.Round(time.Millisecond))
		}
		return result, fmt.Errorf("%w (容器=%s, 时限=%s)", ErrRenderTimeout, containerName, timeout)
	}

	result.RawOutput = outBuf.String()

	// 5. 处理退出码与日志清洗
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			result.ExitCode = exitErr.ExitCode()
		}
		parsed := ParseErrorLog(result.RawOutput)
		result.ParsedError = &parsed
		return result, fmt.Errorf("%w (exit=%d): %s", ErrRenderFailed, result.ExitCode, parsed.Signature)
	}

	result.ExitCode = 0

	// 6. 校验并定位输出的非空 MP4 文件
	videoPath, err := findOutputMP4(absWorkDir, sceneName)
	if err != nil {
		parsed := ParseErrorLog(result.RawOutput)
		result.ParsedError = &parsed
		return result, fmt.Errorf("%w: %v", ErrVideoNotFound, err)
	}

	result.VideoPath = videoPath
	if useProbe {
		report, reportErr := LoadLayoutReport(absWorkDir)
		if reportErr != nil {
			audit := LayoutAuditResult{
				Passed:  false,
				Issues:  []string{reportErr.Error()},
				Summary: "L2 几何布局审计异常：" + reportErr.Error(),
			}
			result.LayoutAudit = &audit
		} else {
			audit := AuditLayout(report)
			result.LayoutAudit = &audit
		}
	}
	keepWorkDir = true
	return result, nil
}

// buildDockerRunArgs 组装受限隔离容器的完整 docker run 参数列表。
func (r *Runner) buildDockerRunArgs(containerName, absWorkDir string, quality Quality, sceneName string, req RenderRequest, useProbe bool) []string {
	image := r.cfg.Image
	if image == "" {
		image = "agent-manim-sandbox:v1"
	}
	cpus := r.cfg.CPUs
	if cpus == "" {
		cpus = "1.5"
	}
	memory := r.cfg.Memory
	if memory == "" {
		memory = "2g"
	}
	pidsLimit := r.cfg.PIDsLimit
	if pidsLimit <= 0 {
		pidsLimit = 64
	}

	taskLabel := sanitizeIdentifier(req.TaskID)
	if taskLabel == "" {
		taskLabel = "adhoc"
	}

	args := []string{
		"run",
		"--rm",
		"--name", containerName,
		"--network=none",
		"--cpus", cpus,
		"--memory", memory,
		"--memory-swap", memory,
		"--pids-limit", strconv.Itoa(pidsLimit),
		"--security-opt", "no-new-privileges",
		"--label", ManagedLabelKey + "=" + ManagedLabelValue,
		"--label", "task-id=" + taskLabel,
		"--label", fmt.Sprintf("scene-idx=%d", req.SceneIdx),
		"-e", "XDG_CACHE_HOME=/tmp/.cache",
		"-v", absWorkDir + ":/manim",
		"-w", "/manim",
		image,
	}

	// 中间产物写入容器本地 Linux 文件系统 /tmp/manim_media，避免 Windows Docker 挂载卷（VirtioFS）
	// 在 Cairo 写 SVG 后立即被 ElementTree 读取时偶发 0 字节 ParseError，同时显著提升渲染 I/O。
	const containerMediaDir = "/tmp/manim_media"
	const exportVideosDir = "/manim/media/videos"

	if useProbe {
		return append(args,
			"python3",
			"/manim/"+ProbeScriptName,
			"--report", "/manim/"+LayoutReportName,
			"--export-dir", exportVideosDir,
			"--",
			"-"+string(quality),
			"--media_dir", containerMediaDir,
			"--disable_caching",
			"--progress_bar", "none",
			"scene.py",
			sceneName,
		)
	}

	shellScript := fmt.Sprintf(
		`manim -%s --media_dir %s --disable_caching --progress_bar none scene.py "$1" && mkdir -p %s && find %s/videos -type f -name '*.mp4' ! -path '*/partial_movie_files/*' -exec cp {} %s/ \;`,
		string(quality), containerMediaDir, exportVideosDir, containerMediaDir, exportVideosDir,
	)
	return append(args, "sh", "-c", shellScript, "_", sceneName)
}

// forceRemoveContainer 使用独立超时上下文同步强杀并移除指定容器（幂等，容器不存在时忽略）。
func (r *Runner) forceRemoveContainer(containerName string) {
	if containerName == "" {
		return
	}
	rmCtx, cancel := context.WithTimeout(context.Background(), forceRemoveTimeout)
	defer cancel()
	_ = r.newCommand(rmCtx, "rm", "-f", containerName).Run()
}

// CleanupOrphans 扫描并强杀所有带有 managed-by=agent-manim 标签的残留容器，供启动恢复与定时 GC 调用。
func (r *Runner) CleanupOrphans(ctx context.Context) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	listCmd := r.newCommand(
		ctx,
		"ps", "-aq",
		"--filter", "label="+ManagedLabelKey+"="+ManagedLabelValue,
	)
	out, err := listCmd.CombinedOutput()
	if err != nil {
		return 0, fmt.Errorf("查询残留沙箱容器失败: %w (%s)", err, strings.TrimSpace(string(out)))
	}

	ids := strings.Fields(strings.TrimSpace(string(out)))
	if len(ids) == 0 {
		return 0, nil
	}

	rmArgs := append([]string{"rm", "-f"}, ids...)
	rmCmd := r.newCommand(ctx, rmArgs...)
	if rmOut, err := rmCmd.CombinedOutput(); err != nil {
		return 0, fmt.Errorf("清理残留沙箱容器失败: %w (%s)", err, strings.TrimSpace(string(rmOut)))
	}
	return len(ids), nil
}

// findOutputMP4 在 workDir/media/videos 下查找指定 Scene 生成的非空 MP4 成品（跳过 partial_movie_files）。
func findOutputMP4(workDir, sceneName string) (string, error) {
	videosRoot := filepath.Join(workDir, "media", "videos")
	if _, err := os.Stat(videosRoot); err != nil {
		return "", fmt.Errorf("未生成 media/videos 目录: %w", err)
	}

	targetFile := sceneName + ".mp4"
	var (
		exactMatch    string
		fallbackMatch string
	)

	err := filepath.WalkDir(videosRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if d.Name() == "partial_movie_files" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(strings.ToLower(d.Name()), ".mp4") {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Size() == 0 {
			return nil
		}
		if d.Name() == targetFile {
			exactMatch = path
			return filepath.SkipAll
		}
		if fallbackMatch == "" {
			fallbackMatch = path
		}
		return nil
	})
	if err != nil {
		return "", err
	}

	if exactMatch != "" {
		return exactMatch, nil
	}
	if fallbackMatch != "" {
		return fallbackMatch, nil
	}
	return "", fmt.Errorf("在 %s 下未找到非空 %s 文件", videosRoot, targetFile)
}

func buildContainerName(taskID string, sceneIdx, attempt int) string {
	cleanTask := sanitizeIdentifier(taskID)
	if cleanTask == "" {
		cleanTask = "adhoc"
	}
	if len(cleanTask) > 20 {
		cleanTask = cleanTask[:20]
	}

	var randBytes [4]byte
	_, _ = rand.Read(randBytes[:])
	suffix := hex.EncodeToString(randBytes[:])

	return fmt.Sprintf("agent-manim-%s-s%d-a%d-%s", cleanTask, sceneIdx, attempt, suffix)
}

func sanitizeIdentifier(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-_")
}

// tailBuffer 是并发安全的有界尾部缓冲区：超出上限时自动丢弃较早的头部日志，
// 既防止死循环 print 耗尽 Go 进程内存，又保证日志末尾的 Python Traceback 完整留存。
type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf bytes.Buffer
}

func newTailBuffer(maxBytes int) *tailBuffer {
	return &tailBuffer{max: maxBytes}
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	origLen := len(p)
	if t.max <= 0 {
		return origLen, nil
	}

	if len(p) >= t.max {
		t.buf.Reset()
		_, _ = t.buf.Write(p[len(p)-t.max:])
		return origLen, nil
	}

	if t.buf.Len()+len(p) > t.max {
		excess := t.buf.Len() + len(p) - t.max
		t.buf.Next(excess)
	}
	_, _ = t.buf.Write(p)
	return origLen, nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.buf.String()
}
