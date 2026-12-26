package media

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestMergeVideos_SingleSceneCopiesDirectly(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "scene_1.mp4")
	dst := filepath.Join(dir, "final.mp4")
	if err := os.WriteFile(src, []byte("single-scene-mp4-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := MergeVideos(context.Background(), dir, []string{src}, dst, ""); err != nil {
		t.Fatalf("单分镜合并失败: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("读取 final.mp4 失败: %v", err)
	}
	if string(got) != "single-scene-mp4-bytes" {
		t.Errorf("final.mp4 内容不一致: %q", string(got))
	}
}

func TestMergeVideos_EmptyInputReturnsError(t *testing.T) {
	dir := t.TempDir()
	if err := MergeVideos(context.Background(), dir, nil, filepath.Join(dir, "final.mp4"), ""); err == nil {
		t.Fatal("空分镜列表应返回错误")
	}
}
