package api

import (
	"archive/zip"
	"bytes"
	"crypto/rand"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ai-novel/studio/ent"
	"github.com/ai-novel/studio/ent/chapter"
	"github.com/ai-novel/studio/ent/novel"
	"github.com/go-chi/chi/v5"
)

// HandleExportNovel 导出整本小说为 TXT、Markdown 或 EPUB 文件下载。
// 支持 ?format=txt|md|epub（默认 txt）。只导出已保存的章节正文，按章节序号排序。
func (s *Server) HandleExportNovel(w http.ResponseWriter, r *http.Request) {
	if s.db == nil {
		http.Error(w, "database not configured", http.StatusInternalServerError)
		return
	}
	novelID, err := parseIntParam(chi.URLParam(r, "id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	if format == "" {
		format = "txt"
	}
	if format != "txt" && format != "md" && format != "epub" {
		http.Error(w, "format must be txt, md or epub", http.StatusBadRequest)
		return
	}

	row, err := s.db.Novel.Query().Where(novel.ID(novelID)).Only(r.Context())
	if err != nil {
		if ent.IsNotFound(err) {
			http.Error(w, "novel not found", http.StatusNotFound)
			return
		}
		http.Error(w, "failed to load novel", http.StatusInternalServerError)
		return
	}
	rows, err := s.db.Chapter.Query().
		Where(chapter.HasNovelWith(novel.ID(novelID))).
		Order(ent.Asc(chapter.FieldOrder), ent.Asc(chapter.FieldCreatedAt)).
		All(r.Context())
	if err != nil {
		http.Error(w, "failed to load chapters", http.StatusInternalServerError)
		return
	}

	title := strings.TrimSpace(row.Title)
	if title == "" {
		title = "未命名小说"
	}
	if format == "epub" {
		data, err := renderNovelEPUB(title, rows)
		if err != nil {
			http.Error(w, "failed to build epub", http.StatusInternalServerError)
			return
		}
		filename := sanitizeExportFilename(title) + ".epub"
		w.Header().Set("Content-Type", "application/epub+zip")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename*=UTF-8''%s", url.PathEscape(filename)))
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(data)
		return
	}
	content, extension, contentType := renderNovelExport(title, rows, format)

	filename := sanitizeExportFilename(title) + extension
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename*=UTF-8''%s", url.PathEscape(filename)))
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(content))
}

// renderNovelEPUB 用标准库手写最小可用的 EPUB 2/3 兼容包：mimetype、container.xml、
// content.opf、toc.ncx、nav.xhtml 以及每章一个 xhtml 文件。不引入第三方依赖。
func renderNovelEPUB(title string, chapters []*ent.Chapter) ([]byte, error) {
	if len(chapters) == 0 {
		chapters = []*ent.Chapter{{Title: "正文", Order: 1, Content: ""}}
	}
	bookID := "urn:uuid:" + newEPUBUUID()
	modified := time.Now().UTC().Format("2006-01-02T15:04:05Z")
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	// mimetype 必须是第一个条目且不压缩，阅读器靠它识别 EPUB。
	if err := writeEPUBEntry(zw, "mimetype", []byte("application/epub+zip"), zip.Store); err != nil {
		return nil, err
	}
	if err := writeEPUBEntry(zw, "META-INF/container.xml", []byte(`<?xml version="1.0" encoding="UTF-8"?>
<container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container">
  <rootfiles>
    <rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/>
  </rootfiles>
</container>`), zip.Deflate); err != nil {
		return nil, err
	}

	var manifest, spine, navItems strings.Builder
	chapterFiles := make([]string, 0, len(chapters))
	for index, row := range chapters {
		chapterTitle := strings.TrimSpace(row.Title)
		if chapterTitle == "" {
			chapterTitle = fmt.Sprintf("第%d章", row.Order)
		}
		filename := fmt.Sprintf("chapter-%03d.xhtml", index+1)
		chapterFiles = append(chapterFiles, filename)
		body := renderEPUBChapterXHTML(chapterTitle, row.Content)
		if err := writeEPUBEntry(zw, "OEBPS/"+filename, []byte(body), zip.Deflate); err != nil {
			return nil, err
		}
		fmt.Fprintf(&manifest, "    <item id=\"c%d\" href=\"%s\" media-type=\"application/xhtml+xml\"/>\n", index+1, filename)
		fmt.Fprintf(&spine, "    <itemref idref=\"c%d\"/>\n", index+1)
		fmt.Fprintf(&navItems, "      <li><a href=\"%s\">%s</a></li>\n", filename, xmlEscape(chapterTitle))
	}

	opf := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<package xmlns="http://www.idpf.org/2007/opf" version="3.0" unique-identifier="book-id">
  <metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
    <dc:identifier id="book-id">%s</dc:identifier>
    <dc:title>%s</dc:title>
    <dc:language>zh-CN</dc:language>
    <meta property="dcterms:modified">%s</meta>
  </metadata>
  <manifest>
    <item id="nav" href="nav.xhtml" media-type="application/xhtml+xml" properties="nav"/>
    <item id="ncx" href="toc.ncx" media-type="application/x-dtbncx+xml"/>
%s  </manifest>
  <spine toc="ncx">
%s  </spine>
</package>`, bookID, xmlEscape(title), modified, manifest.String(), spine.String())
	if err := writeEPUBEntry(zw, "OEBPS/content.opf", []byte(opf), zip.Deflate); err != nil {
		return nil, err
	}

	nav := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<html xmlns="http://www.w3.org/1999/xhtml" xmlns:epub="http://www.idpf.org/2007/ops" lang="zh-CN">
<head><meta charset="utf-8"/><title>%s</title></head>
<body>
  <nav epub:type="toc" id="toc">
    <h1>目录</h1>
    <ol>
%s    </ol>
  </nav>
</body>
</html>`, xmlEscape(title), navItems.String())
	if err := writeEPUBEntry(zw, "OEBPS/nav.xhtml", []byte(nav), zip.Deflate); err != nil {
		return nil, err
	}

	var ncxPoints strings.Builder
	for index, row := range chapters {
		chapterTitle := strings.TrimSpace(row.Title)
		if chapterTitle == "" {
			chapterTitle = fmt.Sprintf("第%d章", row.Order)
		}
		fmt.Fprintf(&ncxPoints, `    <navPoint id="np%d" playOrder="%d"><navLabel><text>%s</text></navLabel><content src="%s"/></navPoint>
`, index+1, index+1, xmlEscape(chapterTitle), chapterFiles[index])
	}
	ncx := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<ncx xmlns="http://www.daisy.org/z3986/2005/ncx/" version="2005-1">
  <head><meta name="dtb:uid" content="%s"/></head>
  <docTitle><text>%s</text></docTitle>
  <navMap>
%s  </navMap>
</ncx>`, bookID, xmlEscape(title), ncxPoints.String())
	if err := writeEPUBEntry(zw, "OEBPS/toc.ncx", []byte(ncx), zip.Deflate); err != nil {
		return nil, err
	}

	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeEPUBEntry(zw *zip.Writer, name string, data []byte, method uint16) error {
	header := &zip.FileHeader{Name: name, Method: method}
	header.SetModTime(time.Now())
	writer, err := zw.CreateHeader(header)
	if err != nil {
		return err
	}
	_, err = writer.Write(data)
	return err
}

func renderEPUBChapterXHTML(title, content string) string {
	var body strings.Builder
	paragraphs := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	for _, paragraph := range paragraphs {
		trimmed := strings.TrimSpace(paragraph)
		if trimmed == "" {
			continue
		}
		fmt.Fprintf(&body, "    <p>%s</p>\n", xmlEscape(trimmed))
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<html xmlns="http://www.w3.org/1999/xhtml" lang="zh-CN">
<head><meta charset="utf-8"/><title>%s</title></head>
<body>
  <h2>%s</h2>
%s</body>
</html>`, xmlEscape(title), xmlEscape(title), body.String())
}

func xmlEscape(value string) string {
	var builder strings.Builder
	_ = xml.EscapeText(&builder, []byte(value))
	return builder.String()
}

func newEPUBUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// renderNovelExport 将小说渲染为导出文本，返回正文、文件扩展名与 Content-Type。
func renderNovelExport(title string, chapters []*ent.Chapter, format string) (content, extension, contentType string) {
	var builder strings.Builder
	if format == "md" {
		fmt.Fprintf(&builder, "# %s\n\n", title)
		for index, row := range chapters {
			chapterTitle := strings.TrimSpace(row.Title)
			if chapterTitle == "" {
				chapterTitle = fmt.Sprintf("第%d章", row.Order)
			}
			fmt.Fprintf(&builder, "## %s\n\n", chapterTitle)
			builder.WriteString(strings.TrimSpace(row.Content))
			builder.WriteString("\n")
			if index < len(chapters)-1 {
				builder.WriteString("\n")
			}
		}
		return builder.String(), ".md", "text/markdown; charset=utf-8"
	}

	builder.WriteString(title)
	builder.WriteString("\n\n")
	for index, row := range chapters {
		chapterTitle := strings.TrimSpace(row.Title)
		if chapterTitle == "" {
			chapterTitle = fmt.Sprintf("第%d章", row.Order)
		}
		builder.WriteString(chapterTitle)
		builder.WriteString("\n\n")
		builder.WriteString(strings.TrimSpace(row.Content))
		builder.WriteString("\n\n")
		if index == len(chapters)-1 {
			builder.WriteString("\n")
		}
	}
	return builder.String(), ".txt", "text/plain; charset=utf-8"
}

// sanitizeExportFilename 清理文件名中的路径分隔符与控制字符，避免下载文件名异常。
func sanitizeExportFilename(name string) string {
	replacer := strings.NewReplacer(
		"/", "_", "\\", "_", ":", "_", "*", "_", "?", "_",
		"\"", "_", "<", "_", ">", "_", "|", "_", "\n", " ", "\r", " ", "\t", " ",
	)
	cleaned := strings.TrimSpace(replacer.Replace(name))
	if cleaned == "" {
		return "novel"
	}
	return cleaned
}
