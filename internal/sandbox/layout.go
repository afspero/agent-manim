package sandbox

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	// ProbeScriptName 是写入沙箱工作目录的临时几何探针包装脚本文件名。
	ProbeScriptName = "_manim_probe.py"
	// LayoutReportName 是容器内几何探针输出的 JSON 报告文件名。
	LayoutReportName = "layout_report.json"

	// DefaultSafeX / DefaultSafeY 为 Manim 默认 16:9 画布（14.222 x 8.0）的安全区半宽/半高。
	DefaultSafeX = 6.8
	DefaultSafeY = 3.7

	maxReportedIssuesPerKind = 5
)

//go:embed manim_probe.py
var probeScriptBytes []byte

// ErrLayoutReportNotFound 表示未在工作目录中找到几何探针输出的 layout_report.json。
var ErrLayoutReportNotFound = errors.New("未找到几何布局探针报告 layout_report.json")

// BoundsIssue 描述单个超出画布安全区的 Mobject 越界记录。
type BoundsIssue struct {
	Time          float64  `json:"time"`
	Type          string   `json:"type"`
	Label         string   `json:"label"`
	MinX          float64  `json:"min_x"`
	MaxX          float64  `json:"max_x"`
	MinY          float64  `json:"min_y"`
	MaxY          float64  `json:"max_y"`
	OverflowEdges []string `json:"overflow_edges"`
}

// OverlapIssue 描述一对发生包围盒重叠的文本或公式对象。
type OverlapIssue struct {
	Time         float64 `json:"time"`
	FirstType    string  `json:"first_type"`
	FirstLabel   string  `json:"first_label"`
	SecondType   string  `json:"second_type"`
	SecondLabel  string  `json:"second_label"`
	OverlapRatio float64 `json:"overlap_ratio"`
}

// LayoutReport 对应容器内 manim_probe.py 输出的 layout_report.json 结构。
type LayoutReport struct {
	SceneName         string         `json:"scene_name"`
	SafeX             float64        `json:"safe_x"`
	SafeY             float64        `json:"safe_y"`
	FrameWidth        float64        `json:"frame_width"`
	FrameHeight       float64        `json:"frame_height"`
	Samples           int            `json:"samples"`
	NonEmptySamples   int            `json:"non_empty_samples"`
	MaxVisibleObjects int            `json:"max_visible_objects"`
	OutOfBounds       []BoundsIssue  `json:"out_of_bounds"`
	Overlaps          []OverlapIssue `json:"overlaps"`
	EmptyScreen       bool           `json:"empty_screen"`
}

// LayoutAuditResult 是 L2 确定性几何审计的最终判定与可执行修复建议（可直接存入 vlm_feedback JSONB）。
type LayoutAuditResult struct {
	Passed           bool          `json:"passed"`
	EmptyScreen      bool          `json:"empty_screen"`
	OutOfBoundsCount int           `json:"out_of_bounds_count"`
	OverlapCount     int           `json:"overlap_count"`
	Issues           []string      `json:"issues,omitempty"`
	Summary          string        `json:"summary"`
	Report           *LayoutReport `json:"report,omitempty"`
}

// WriteProbeScript 将内嵌的几何探针包装脚本写入指定工作目录，供容器内 Python 直接调用。
func WriteProbeScript(workDir string) (string, error) {
	dst := filepath.Join(workDir, ProbeScriptName)
	if err := os.WriteFile(dst, probeScriptBytes, 0o644); err != nil {
		return "", fmt.Errorf("写入几何探针脚本失败: %w", err)
	}
	return dst, nil
}

// ParseLayoutReport 解析 layout_report.json 原始字节。
func ParseLayoutReport(data []byte) (*LayoutReport, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil, errors.New("几何布局报告内容为空")
	}
	var report LayoutReport
	if err := json.Unmarshal(data, &report); err != nil {
		return nil, fmt.Errorf("解析 layout_report.json 失败: %w", err)
	}
	if report.SafeX <= 0 {
		report.SafeX = DefaultSafeX
	}
	if report.SafeY <= 0 {
		report.SafeY = DefaultSafeY
	}
	return &report, nil
}

// LoadLayoutReport 从工作目录读取并解析 layout_report.json。
func LoadLayoutReport(workDir string) (*LayoutReport, error) {
	reportPath := filepath.Join(workDir, LayoutReportName)
	data, err := os.ReadFile(reportPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrLayoutReportNotFound, reportPath)
		}
		return nil, fmt.Errorf("读取几何布局报告失败: %w", err)
	}
	return ParseLayoutReport(data)
}

// AuditLayout 根据几何探针报告执行 0-Token 确定性规则判定，并生成给 Repair Agent 的精简诊断。
func AuditLayout(report *LayoutReport) LayoutAuditResult {
	if report == nil {
		return LayoutAuditResult{
			Passed:  false,
			Issues:  []string{"缺少几何布局探针报告"},
			Summary: "L2 几何布局审计未通过：缺少几何布局探针报告",
		}
	}

	safeX := report.SafeX
	if safeX <= 0 {
		safeX = DefaultSafeX
	}
	safeY := report.SafeY
	if safeY <= 0 {
		safeY = DefaultSafeY
	}

	emptyScreen := report.EmptyScreen || (report.Samples > 0 && report.NonEmptySamples == 0)

	var issues []string
	if emptyScreen {
		issues = append(issues, "空屏: 全程未检测到可见 Mobject，请检查是否正确调用 self.play(...) 且元素透明度大于 0")
	}

	for i, oob := range report.OutOfBounds {
		if i >= maxReportedIssuesPerKind {
			issues = append(issues, fmt.Sprintf("越界: 另有 %d 处画布越界未展开，请整体检查缩放与定位", len(report.OutOfBounds)-maxReportedIssuesPerKind))
			break
		}
		edges := strings.Join(oob.OverflowEdges, "/")
		if edges == "" {
			edges = "boundary"
		}
		issues = append(issues, fmt.Sprintf(
			"越界: %s(%q) 在 t=%.1fs 超出安全区[%s] (X:[%.2f, %.2f], Y:[%.2f, %.2f]，安全范围 X:[-%.1f, %.1f], Y:[-%.1f, %.1f])，请缩小字号或调用 scale_to_fit_width / to_edge",
			oob.Type, oob.Label, oob.Time, edges, oob.MinX, oob.MaxX, oob.MinY, oob.MaxY, safeX, safeX, safeY, safeY,
		))
	}

	for i, ov := range report.Overlaps {
		if i >= maxReportedIssuesPerKind {
			issues = append(issues, fmt.Sprintf("重叠: 另有 %d 处文本/公式重叠未展开，请统一调整布局间距", len(report.Overlaps)-maxReportedIssuesPerKind))
			break
		}
		issues = append(issues, fmt.Sprintf(
			"重叠: %s(%q) 与 %s(%q) 在 t=%.1fs 发生包围盒重叠(重叠率 %.0f%%)，请使用 next_to(..., buff=0.5) 或 VGroup.arrange 拉开间距",
			ov.FirstType, ov.FirstLabel, ov.SecondType, ov.SecondLabel, ov.Time, ov.OverlapRatio*100,
		))
	}

	res := LayoutAuditResult{
		Passed:           len(issues) == 0,
		EmptyScreen:      emptyScreen,
		OutOfBoundsCount: len(report.OutOfBounds),
		OverlapCount:     len(report.Overlaps),
		Issues:           issues,
		Report:           report,
	}

	if res.Passed {
		res.Summary = fmt.Sprintf("L2 几何布局审计通过（采样 %d 次，最大可见对象 %d 个）", report.Samples, report.MaxVisibleObjects)
	} else {
		res.Summary = "L2 几何布局审计未通过：\n- " + strings.Join(issues, "\n- ")
	}
	return res
}
