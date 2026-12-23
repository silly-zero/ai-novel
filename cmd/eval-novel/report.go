package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// writeReport 输出报告 JSON。opts.out 为空时写到 stdout；否则写入文件并打印对比结果。
func writeReport(out string, report evalReport) error {
	encoded, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	if strings.TrimSpace(out) == "" {
		_, err = os.Stdout.Write(encoded)
		return err
	}
	if err := os.WriteFile(out, encoded, 0o644); err != nil {
		return fmt.Errorf("write report %s: %w", out, err)
	}
	fmt.Fprintf(os.Stderr, "[eval] report written to %s (total %.2f)\n", out, report.TotalScore)
	return nil
}

// loadReport 读取之前的报告用于对比基线。
func loadReport(path string) (evalReport, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return evalReport{}, err
	}
	var report evalReport
	if err := json.Unmarshal(data, &report); err != nil {
		return evalReport{}, fmt.Errorf("decode report %s: %w", path, err)
	}
	return report, nil
}

// compareReports 生成基线对比的文本摘要（只在有 -baseline 时调用）。
func compareReports(baseline, current evalReport) string {
	var builder strings.Builder
	fmt.Fprintf(&builder, "baseline (%s) -> current (%s)\n", baseline.Label, current.Label)
	deltas := []struct {
		name       string
		old, value float64
	}{
		{"continuity", baseline.Scores.Continuity, current.Scores.Continuity},
		{"character_consistency", baseline.Scores.CharacterConsistency, current.Scores.CharacterConsistency},
		{"plot_progression", baseline.Scores.PlotProgression, current.Scores.PlotProgression},
		{"prose", baseline.Scores.Prose, current.Scores.Prose},
		{"total", baseline.TotalScore, current.TotalScore},
	}
	for _, delta := range deltas {
		fmt.Fprintf(&builder, "  %-22s %.2f -> %.2f (%+.2f)\n", delta.name, delta.old, delta.value, delta.value-delta.old)
	}
	return builder.String()
}
