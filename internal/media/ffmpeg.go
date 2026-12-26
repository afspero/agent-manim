// Package media 提供基于 FFmpeg 的多镜无损拼接（及容器兜底）等确定性媒体处理能力。
package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// MergeVideos 将多个分镜 MP4 按顺序拼接为单个最终成片 outPath。
// - 单分镜时直接拷贝（0ms 零重编码）
// - 多分镜时优先调用本机 ffmpeg 执行无损 concat；若本机未安装 ffmpeg，自动复用沙箱镜像内的 ffmpeg
func MergeVideos(ctx context.Context, taskDir string, sceneFiles []string, outPath string, sandboxImage string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(sceneFiles) == 0 {
		return errors.New("没有可拼接的分镜视频文件")
	}

	absOut, err := filepath.Abs(outPath)
	if err != nil {
		return fmt.Errorf("解析成片输出路径失败: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(absOut), 0o755); err != nil {
		return fmt.Errorf("创建成片输出目录失败: %w", err)
	}

	// 单分镜直接复制为 final.mp4
	if len(sceneFiles) == 1 {
		return copyFile(sceneFiles[0], absOut)
	}

	absDir, err := filepath.Abs(taskDir)
	if err != nil {
		return fmt.Errorf("解析任务目录失败: %w", err)
	}

	// 生成 FFmpeg concat 清单（使用相对文件名，兼容宿主机与容器内 /manim 路径）
	var listContent strings.Builder
	for _, f := range sceneFiles {
		rel, err := filepath.Rel(absDir, f)
		if err != nil || strings.HasPrefix(rel, "..") {
			return fmt.Errorf("分镜文件 %s 不在任务目录 %s 内", f, absDir)
		}
		rel = filepath.ToSlash(rel)
		escaped := strings.ReplaceAll(rel, "'", `'\''`)
		fmt.Fprintf(&listContent, "file '%s'\n", escaped)
	}

	concatName := "concat_list.txt"
	concatPath := filepath.Join(absDir, concatName)
	if err := os.WriteFile(concatPath, []byte(listContent.String()), 0o644); err != nil {
		return fmt.Errorf("写入 concat 清单失败: %w", err)
	}
	defer func() { _ = os.Remove(concatPath) }()

	outRel, err := filepath.Rel(absDir, absOut)
	if err != nil || strings.HasPrefix(outRel, "..") {
		return fmt.Errorf("输出文件 %s 必须位于任务目录 %s 内", absOut, absDir)
	}
	outRel = filepath.ToSlash(outRel)

	// 优先使用宿主机 ffmpeg，其次回退到沙箱镜像内的 ffmpeg（零额外安装）
	if ffmpegBin, err := exec.LookPath("ffmpeg"); err == nil && ffmpegBin != "" {
		if err := runHostFFmpegConcat(ctx, ffmpegBin, absDir, concatName, outRel); err == nil {
			return verifyNonEmptyFile(absOut)
		}
		// 若无损 copy 因编码参数轻微差异失败，尝试重编码兜底
		if err := runHostFFmpegReencode(ctx, ffmpegBin, absDir, concatName, outRel); err != nil {
			return fmt.Errorf("本机 FFmpeg 拼接失败: %w", err)
		}
		return verifyNonEmptyFile(absOut)
	}

	if strings.TrimSpace(sandboxImage) == "" {
		sandboxImage = "agent-manim-sandbox:v1"
	}
	if err := runDockerFFmpegConcat(ctx, sandboxImage, absDir, concatName, outRel); err != nil {
		return fmt.Errorf("容器内 FFmpeg 拼接失败: %w", err)
	}
	return verifyNonEmptyFile(absOut)
}

func runHostFFmpegConcat(ctx context.Context, bin, workDir, concatName, outRel string) error {
	cmd := exec.CommandContext(ctx, bin,
		"-y",
		"-f", "concat",
		"-safe", "0",
		"-i", concatName,
		"-c", "copy",
		"-movflags", "+faststart",
		outRel,
	)
	cmd.Dir = workDir
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func runHostFFmpegReencode(ctx context.Context, bin, workDir, concatName, outRel string) error {
	cmd := exec.CommandContext(ctx, bin,
		"-y",
		"-f", "concat",
		"-safe", "0",
		"-i", concatName,
		"-c:v", "libx264",
		"-pix_fmt", "yuv420p",
		"-movflags", "+faststart",
		outRel,
	)
	cmd.Dir = workDir
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func runDockerFFmpegConcat(ctx context.Context, image, absDir, concatName, outRel string) error {
	// 先无损 copy，若流参数不一致则自动回退 libx264 重编码
	shell := `ffmpeg -y -f concat -safe 0 -i "$1" -c copy -movflags +faststart "$2" || ffmpeg -y -f concat -safe 0 -i "$1" -c:v libx264 -pix_fmt yuv420p -movflags +faststart "$2"`
	cmd := exec.CommandContext(ctx, "docker",
		"run", "--rm",
		"--network=none",
		"--cpus", "1.5",
		"--memory", "1g",
		"--label", "managed-by=agent-manim",
		"-v", absDir+":/manim",
		"-w", "/manim",
		image,
		"sh", "-c", shell, "_", concatName, outRel,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func verifyNonEmptyFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("未找到拼接生成的成片文件: %w", err)
	}
	if info.Size() == 0 {
		return errors.New("拼接生成的成片文件大小为 0")
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	return out.Close()
}
