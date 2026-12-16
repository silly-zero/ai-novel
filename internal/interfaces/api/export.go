package api

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/ai-novel/studio/ent"
	"github.com/ai-novel/studio/ent/chapter"
	"github.com/ai-novel/studio/ent/novel"
	"github.com/go-chi/chi/v5"
)

// HandleExportNovel 导出整本小说为 TXT 或 Markdown 文件下载。
// 支持 ?format=txt|md（默认 txt）。只导出已保存的章节正文，按章节序号排序。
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
	if format != "txt" && format != "md" {
		http.Error(w, "format must be txt or md", http.StatusBadRequest)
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
	content, extension, contentType := renderNovelExport(title, rows, format)

	filename := sanitizeExportFilename(title) + extension
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename*=UTF-8''%s", url.PathEscape(filename)))
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(content))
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
