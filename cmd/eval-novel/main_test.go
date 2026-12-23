package main

import (
	"strings"
	"testing"
)

func TestParseJudgeResponseAcceptsPlainAndFencedJSON(t *testing.T) {
	for _, test := range []struct {
		name     string
		response string
	}{
		{name: "plain", response: `{"continuity":8,"character_consistency":7.5,"plot_progression":8,"prose":7,"summary":"还行"}`},
		{name: "fenced", response: "```json\n{\"continuity\":8,\"character_consistency\":7.5,\"plot_progression\":8,\"prose\":7}\n```"},
		{name: "prose wrapped", response: "评分如下：{\"continuity\":8,\"character_consistency\":7.5,\"plot_progression\":8,\"prose\":7} 以上。"},
	} {
		t.Run(test.name, func(t *testing.T) {
			scores, err := parseJudgeResponse(test.response)
			if err != nil {
				t.Fatal(err)
			}
			if scores.Continuity != 8 || scores.CharacterConsistency != 7.5 || scores.Prose != 7 {
				t.Fatalf("scores = %#v", scores)
			}
		})
	}
}

func TestParseJudgeResponseRejectsOutOfRangeAndGarbage(t *testing.T) {
	for _, response := range []string{
		"not json at all",
		`{"continuity":11,"character_consistency":7,"plot_progression":8,"prose":7}`,
		`{"continuity":-1,"character_consistency":7,"plot_progression":8,"prose":7}`,
		`{"continuity":8}`,
	} {
		if _, err := parseJudgeResponse(response); err == nil {
			t.Fatalf("response %q was accepted", response)
		}
	}
}

func TestEvalScoresTotalIsAverage(t *testing.T) {
	scores := evalScores{Continuity: 8, CharacterConsistency: 7, PlotProgression: 9, Prose: 6}
	if got := scores.Total(); got != 7.5 {
		t.Fatalf("total = %v, want 7.5", got)
	}
}

func TestReadTerminalFromSSEExtractsTerminal(t *testing.T) {
	stream := strings.Join([]string{
		"event: start",
		`data: {"generation_id":"gen-1"}`,
		"",
		"event: token",
		`data: {"token":"正文"}`,
		"",
		"event: terminal",
		`data: {"generation_id":"gen-1","status":"success","persisted":true,"chapter_id":"11","review_warning":"提示"}`,
		"",
	}, "\n")
	terminal, err := readTerminalFromSSE(strings.NewReader(stream))
	if err != nil {
		t.Fatal(err)
	}
	if terminal.Status != "success" || terminal.ChapterID != "11" || terminal.ReviewWarning != "提示" {
		t.Fatalf("terminal = %#v", terminal)
	}
}

func TestReadTerminalFromSSERejectsInvalidTerminal(t *testing.T) {
	for _, stream := range []string{
		"event: start\ndata: {\"generation_id\":\"gen-1\"}\n\n",
		"event: terminal\ndata: {\"generation_id\":\"gen-1\",\"status\":\"weird\"}\n\n",
		"event: terminal\ndata: not-json\n\n",
	} {
		if _, err := readTerminalFromSSE(strings.NewReader(stream)); err == nil {
			t.Fatalf("stream %q was accepted", stream)
		}
	}
}

func TestParseOptionsValidatesRequiredFlags(t *testing.T) {
	if _, err := parseOptions([]string{"-chapters", "0"}); err == nil {
		t.Fatal("chapters=0 was accepted")
	}
	if _, err := parseOptions([]string{"-idea", "  "}); err == nil {
		t.Fatal("blank idea was accepted")
	}
	if _, err := parseOptions([]string{"extra-arg"}); err == nil {
		t.Fatal("positional arg was accepted")
	}
	opts, err := parseOptions([]string{"-base-url", "http://127.0.0.1:8081/", "-chapters", "2"})
	if err != nil {
		t.Fatal(err)
	}
	if opts.baseURL != "http://127.0.0.1:8081" || opts.chapters != 2 {
		t.Fatalf("opts = %#v", opts)
	}
}

func TestCompareReportsPrintsDeltas(t *testing.T) {
	baseline := evalReport{Label: "old", Scores: evalScores{Continuity: 7, CharacterConsistency: 7, PlotProgression: 7, Prose: 7}, TotalScore: 7}
	current := evalReport{Label: "new", Scores: evalScores{Continuity: 8, CharacterConsistency: 7.5, PlotProgression: 7, Prose: 6.5}, TotalScore: 7.25}
	got := compareReports(baseline, current)
	for _, want := range []string{"baseline (old) -> current (new)", "continuity", "7.00 -> 8.00 (+1.00)", "total", "7.00 -> 7.25 (+0.25)"} {
		if !strings.Contains(got, want) {
			t.Fatalf("comparison missing %q:\n%s", want, got)
		}
	}
}
