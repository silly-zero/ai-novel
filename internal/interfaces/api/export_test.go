package api

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ai-novel/studio/ent"
	"github.com/ai-novel/studio/ent/chapter"
	"github.com/ai-novel/studio/ent/novel"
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

func TestRenderNovelEPUBProducesValidZipEntries(t *testing.T) {
	chapters := []*ent.Chapter{
		{Title: "第一章 出发 <序>", Order: 1, Content: "少年背起行囊。\n\n风起于青萍之末。"},
		{Title: "", Order: 2, Content: "第二段正文。"},
	}
	data, err := renderNovelEPUB("测试小说 & 副标题", chapters)
	if err != nil {
		t.Fatalf("renderNovelEPUB error: %v", err)
	}
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("epub is not a valid zip: %v", err)
	}
	names := make(map[string]bool, len(reader.File))
	for _, file := range reader.File {
		names[file.Name] = true
	}
	for _, want := range []string{
		"mimetype",
		"META-INF/container.xml",
		"OEBPS/content.opf",
		"OEBPS/nav.xhtml",
		"OEBPS/toc.ncx",
		"OEBPS/chapter-001.xhtml",
		"OEBPS/chapter-002.xhtml",
	} {
		if !names[want] {
			t.Fatalf("epub missing entry %q: %v", want, names)
		}
	}
	// mimetype 必须不压缩且位于第一个条目。
	if reader.File[0].Name != "mimetype" || reader.File[0].Method != zip.Store {
		t.Fatalf("first entry = %q method=%d, want uncompressed mimetype", reader.File[0].Name, reader.File[0].Method)
	}
	read := func(name string) string {
		file, openErr := reader.Open(name)
		if openErr != nil {
			t.Fatalf("open %s: %v", name, openErr)
		}
		defer file.Close()
		content, readErr := io.ReadAll(file)
		if readErr != nil {
			t.Fatal(readErr)
		}
		return string(content)
	}
	if got := read("mimetype"); got != "application/epub+zip" {
		t.Fatalf("mimetype = %q", got)
	}
	chapter1 := read("OEBPS/chapter-001.xhtml")
	if !strings.Contains(chapter1, "少年背起行囊。") || !strings.Contains(chapter1, "风起于青萍之末。") {
		t.Fatalf("chapter1 missing content: %s", chapter1)
	}
	// 特殊字符必须被 XML 转义。
	if !strings.Contains(chapter1, "第一章 出发 &lt;序&gt;") {
		t.Fatalf("chapter1 title not escaped: %s", chapter1)
	}
	opf := read("OEBPS/content.opf")
	if !strings.Contains(opf, "测试小说 &amp; 副标题") || !strings.Contains(opf, `href="chapter-001.xhtml"`) {
		t.Fatalf("opf invalid: %s", opf)
	}
}

func TestExportNovelEPUBEndpointPostgres(t *testing.T) {
	client, ctx := openCodexTestClient(t)
	novelRow := createCodexTestNovel(t, ctx, client, 1, 2)
	if err := client.Novel.UpdateOneID(novelRow.ID).SetTitle("导出的书").Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := client.Chapter.Update().
		Where(chapter.HasNovelWith(novel.ID(novelRow.ID)), chapter.OrderEQ(1)).
		SetTitle("第一章 起").SetContent("甲章节正文").Exec(ctx); err != nil {
		t.Fatal(err)
	}
	server := newServer(&generationTestEngine{}, client)
	rec := httptest.NewRecorder()
	server.router.ServeHTTP(rec, httptest.NewRequest(
		http.MethodGet,
		fmt.Sprintf("/api/v1/novels/%d/export?format=epub", novelRow.ID),
		nil,
	))
	if rec.Code != http.StatusOK {
		t.Fatalf("export epub status=%d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/epub+zip" {
		t.Fatalf("Content-Type = %q", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "attachment") || !strings.Contains(cd, ".epub") {
		t.Fatalf("Content-Disposition = %q", cd)
	}
	if _, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len())); err != nil {
		t.Fatalf("response is not a valid epub zip: %v", err)
	}
}

func TestRenderNovelExportFormatsGeneratedChapterTitles(t *testing.T) {
	chapters := []*ent.Chapter{
		{Title: "密门之后", Order: 1, Content: "正文一"},
		{Title: "第2章 血书现世", Order: 2, Content: "正文二"},
		{Title: "", Order: 3, Content: "正文三"},
	}
	txt, _, _ := renderNovelExport("书名", chapters, "txt")
	for _, want := range []string{"第1章 · 密门之后", "第2章 血书现世", "第3章"} {
		if !strings.Contains(txt, want) {
			t.Fatalf("txt missing %q: %q", want, txt)
		}
	}
	if strings.Contains(txt, "第2章 · 第2章") || strings.Contains(txt, "第1章 · 第1章") {
		t.Fatalf("txt double-prefixed chapter number: %q", txt)
	}
	md, _, _ := renderNovelExport("书名", chapters, "md")
	if !strings.Contains(md, "## 第1章 · 密门之后") || !strings.Contains(md, "## 第2章 血书现世") {
		t.Fatalf("md titles wrong: %q", md)
	}
}

func TestFormatChapterTitleMatchesFrontendRules(t *testing.T) {
	for _, test := range []struct {
		order int
		title string
		want  string
	}{
		{order: 3, title: "", want: "第3章"},
		{order: 3, title: "   ", want: "第3章"},
		{order: 3, title: "第3章", want: "第3章"},
		{order: 3, title: "密门之后", want: "第3章 · 密门之后"},
		{order: 3, title: "第3章 密门之后", want: "第3章 密门之后"},
		{order: 3, title: "第三章 密门之后", want: "第三章 密门之后"},
	} {
		if got := formatChapterTitle(test.order, test.title); got != test.want {
			t.Fatalf("formatChapterTitle(%d, %q) = %q, want %q", test.order, test.title, got, test.want)
		}
	}
}
