package api

import (
	"strings"
	"testing"

	"github.com/ai-novel/studio/ent"
)

func TestRenderNovelExportTxtAndMarkdown(t *testing.T) {
	chapters := []*ent.Chapter{
		{Title: "第一章 出发", Order: 1, Content: "  少年背起行囊。  "},
		{Title: "", Order: 2, Content: "风起于青萍之末。"},
	}
	txt, ext, contentType := renderNovelExport("测试小说", chapters, "txt")
	if ext != ".txt" || !strings.HasPrefix(contentType, "text/plain") {
		t.Fatalf("txt meta = %q %q", ext, contentType)
	}
	for _, want := range []string{"测试小说", "第一章 出发", "少年背起行囊。", "第2章", "风起于青萍之末。"} {
		if !strings.Contains(txt, want) {
			t.Fatalf("txt missing %q: %q", want, txt)
		}
	}
	if strings.Contains(txt, "  少年") {
		t.Fatalf("txt did not trim content: %q", txt)
	}

	md, ext, contentType := renderNovelExport("测试小说", chapters, "md")
	if ext != ".md" || !strings.HasPrefix(contentType, "text/markdown") {
		t.Fatalf("md meta = %q %q", ext, contentType)
	}
	for _, want := range []string{"# 测试小说", "## 第一章 出发", "## 第2章"} {
		if !strings.Contains(md, want) {
			t.Fatalf("md missing %q: %q", want, md)
		}
	}
}

func TestSanitizeExportFilename(t *testing.T) {
	if got := sanitizeExportFilename(`a/b:c*d?e"f<g>h|i`); strings.ContainsAny(got, `/\:*?"<>|`) {
		t.Fatalf("sanitize left unsafe chars: %q", got)
	}
	if got := sanitizeExportFilename("   "); got != "novel" {
		t.Fatalf("empty title -> %q, want novel", got)
	}
}
