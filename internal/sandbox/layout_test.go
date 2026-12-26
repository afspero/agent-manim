package sandbox

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEmbeddedProbeMatchesDockerSource(t *testing.T) {
	dockerProbePath := filepath.Join("..", "..", "docker", "manim-sandbox", "manim_probe.py")
	dockerBytes, err := os.ReadFile(dockerProbePath)
	if err != nil {
		t.Fatalf("读取 docker 侧探针脚本失败: %v", err)
	}
	if !bytes.Equal(dockerBytes, probeScriptBytes) {
		t.Fatalf("internal/sandbox/manim_probe.py 与 docker/manim-sandbox/manim_probe.py 内容不一致，请同步更新")
	}
}

func TestParseAndAuditLayout_Pass(t *testing.T) {
	raw := `{
		"scene_name": "MainScene",
		"safe_x": 6.8,
		"safe_y": 3.7,
		"frame_width": 14.222,
		"frame_height": 8.0,
		"samples": 3,
		"non_empty_samples": 3,
		"max_visible_objects": 2,
		"out_of_bounds": [],
		"overlaps": [],
		"empty_screen": false
	}`

	report, err := ParseLayoutReport([]byte(raw))
	if err != nil {
		t.Fatalf("ParseLayoutReport 失败: %v", err)
	}
	audit := AuditLayout(report)
	if !audit.Passed {
		t.Fatalf("合法布局应通过审计，实际: %+v", audit)
	}
	if audit.OutOfBoundsCount != 0 || audit.OverlapCount != 0 || audit.EmptyScreen {
		t.Errorf("合法布局计数异常: %+v", audit)
	}
	if !strings.Contains(audit.Summary, "通过") {
		t.Errorf("Summary 应表明通过，实际: %q", audit.Summary)
	}
}

func TestAuditLayout_DetectsOutOfBoundsAndOverlap(t *testing.T) {
	raw := `{
		"scene_name": "BadScene",
		"safe_x": 6.8,
		"safe_y": 3.7,
		"samples": 2,
		"non_empty_samples": 2,
		"max_visible_objects": 2,
		"out_of_bounds": [
			{
				"time": 1.0,
				"type": "Text",
				"label": "这是一段超级长以至于超出画布左右边界的标题",
				"min_x": -7.95,
				"max_x": 7.95,
				"min_y": 2.9,
				"max_y": 3.5,
				"overflow_edges": ["left", "right"]
			}
		],
		"overlaps": [
			{
				"time": 1.5,
				"first_type": "Text",
				"first_label": "标题A",
				"second_type": "MathTex",
				"second_label": "e^{i\\pi}+1=0",
				"overlap_ratio": 0.45
			}
		],
		"empty_screen": false
	}`

	report, err := ParseLayoutReport([]byte(raw))
	if err != nil {
		t.Fatalf("ParseLayoutReport 失败: %v", err)
	}
	audit := AuditLayout(report)
	if audit.Passed {
		t.Fatalf("存在越界与重叠的布局不应通过审计: %+v", audit)
	}
	if audit.OutOfBoundsCount != 1 || audit.OverlapCount != 1 {
		t.Errorf("期望 OutOfBoundsCount=1, OverlapCount=1，实际: %+v", audit)
	}
	if !strings.Contains(audit.Summary, "越界") || !strings.Contains(audit.Summary, "left/right") {
		t.Errorf("Summary 缺少越界诊断: %q", audit.Summary)
	}
	if !strings.Contains(audit.Summary, "重叠") || !strings.Contains(audit.Summary, "45%") {
		t.Errorf("Summary 缺少重叠诊断: %q", audit.Summary)
	}
}

func TestAuditLayout_DetectsEmptyScreen(t *testing.T) {
	report := &LayoutReport{
		SceneName:       "EmptyScene",
		Samples:         2,
		NonEmptySamples: 0,
		EmptyScreen:     true,
	}
	audit := AuditLayout(report)
	if audit.Passed || !audit.EmptyScreen {
		t.Fatalf("空屏场景不应通过审计，实际: %+v", audit)
	}
	if !strings.Contains(audit.Summary, "空屏") {
		t.Errorf("Summary 应包含空屏提示，实际: %q", audit.Summary)
	}
}

func TestLoadLayoutReport_MissingFile(t *testing.T) {
	_, err := LoadLayoutReport(t.TempDir())
	if !errors.Is(err, ErrLayoutReportNotFound) {
		t.Fatalf("期望返回 ErrLayoutReportNotFound，实际: %v", err)
	}
}

func TestWriteProbeScript(t *testing.T) {
	dir := t.TempDir()
	path, err := WriteProbeScript(dir)
	if err != nil {
		t.Fatalf("WriteProbeScript 失败: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Size() == 0 {
		t.Fatalf("探针脚本未正常写入: path=%q, err=%v", path, err)
	}
}
