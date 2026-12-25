package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

type apiClient struct {
	baseURL string
	client  *http.Client
}

func newAPIClient(baseURL string) *apiClient {
	return &apiClient{
		baseURL: baseURL,
		client:  &http.Client{},
	}
}

func (c *apiClient) doJSON(ctx context.Context, method, path string, payload any) ([]byte, error) {
	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return nil, err
	}
	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := c.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("%s %s: %d %s", method, path, response.StatusCode, strings.TrimSpace(string(data)))
	}
	return data, nil
}

func (c *apiClient) createNovel(ctx context.Context, opts evalOptions) (string, error) {
	data, err := c.doJSON(ctx, http.MethodPost, "/api/v1/novels", map[string]any{
		"title":       opts.title,
		"description": "automated evaluation run",
	})
	if err != nil {
		return "", err
	}
	var response struct {
		Item struct {
			ID string `json:"id"`
		} `json:"item"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return "", fmt.Errorf("decode create novel response: %w", err)
	}
	if response.Item.ID == "" {
		return "", fmt.Errorf("create novel response missing id: %s", string(data))
	}
	return response.Item.ID, nil
}

func (c *apiClient) deleteNovel(ctx context.Context, novelID string) error {
	_, err := c.doJSON(ctx, http.MethodDelete, "/api/v1/novels/"+novelID, map[string]any{"confirm": true})
	return err
}

func (c *apiClient) setNovelIdea(ctx context.Context, novelID, idea, outline, stylePrompt string) error {
	payload := map[string]any{"idea": idea}
	if strings.TrimSpace(outline) != "" {
		payload["outline"] = outline
	}
	if strings.TrimSpace(stylePrompt) != "" {
		payload["style_prompt"] = stylePrompt
	}
	_, err := c.doJSON(ctx, http.MethodPut, "/api/v1/novels/"+novelID, payload)
	return err
}

// generateAndSaveOutline 先用 preview-context 生成全书大纲，再写回小说。
// 不先落盘大纲的话，每章生成时 Architect 都会从 idea 重新生成一遍大纲，
// 不同章节可能得到不同的人物名/设定（实测出现过主角名从“陆铮”变成“沈砚”），
// 评测结果会被这种不一致污染。正式使用时前端同样要求先保存大纲。
func (c *apiClient) generateAndSaveOutline(ctx context.Context, novelID, idea string) (string, error) {
	data, err := c.doJSON(ctx, http.MethodPost, "/api/v1/novel/preview-context", map[string]any{
		"novel_id":      jsonNumber(novelID),
		"chapter_index": 1,
		"idea":          idea,
		"outline_mode":  "full",
	})
	if err != nil {
		return "", err
	}
	var response struct {
		FullOutline string `json:"full_outline"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return "", fmt.Errorf("decode preview-context response: %w", err)
	}
	outline := strings.TrimSpace(response.FullOutline)
	if outline == "" {
		return "", fmt.Errorf("preview-context returned an empty outline")
	}
	if _, err := c.doJSON(ctx, http.MethodPut, "/api/v1/novels/"+novelID, map[string]any{"outline": outline}); err != nil {
		return "", fmt.Errorf("save outline: %w", err)
	}
	return outline, nil
}

// generationTerminal 对应后端 SSE terminal 事件的载荷。
type generationTerminal struct {
	GenerationID  string   `json:"generation_id"`
	Status        string   `json:"status"`
	Message       string   `json:"message"`
	ChapterID     string   `json:"chapter_id"`
	ChapterIDs    []string `json:"chapter_ids"`
	Persisted     bool     `json:"persisted"`
	ReviewWarning string   `json:"review_warning"`
}

// generateChapter 发起一次章节生成并消费 SSE 流，返回 terminal 事件。
func (c *apiClient) generateChapter(ctx context.Context, novelID string, chapterIndex int) (generationTerminal, error) {
	payload := map[string]any{
		"novel_id":      jsonNumber(novelID),
		"chapter_index": chapterIndex,
		"persist":       true,
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return generationTerminal{}, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/v1/novel/generate", bytes.NewReader(encoded))
	if err != nil {
		return generationTerminal{}, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "text/event-stream")
	response, err := c.client.Do(request)
	if err != nil {
		return generationTerminal{}, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		data, _ := io.ReadAll(response.Body)
		return generationTerminal{}, fmt.Errorf("generate: %d %s", response.StatusCode, strings.TrimSpace(string(data)))
	}
	return readTerminalFromSSE(response.Body)
}

// jsonNumber 让 novel_id 以 JSON 数字而非字符串发送（后端要求正整数）。
func jsonNumber(value string) json.Number {
	return json.Number(value)
}

func readTerminalFromSSE(body io.Reader) (generationTerminal, error) {
	scanner := bufio.NewScanner(body)
	// 单行 token 可能很长，放大 scanner 缓冲上限（16MB）。
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	var eventName string
	dataLines := make([]string, 0, 1)
	var terminal *generationTerminal
	dispatch := func() error {
		if len(dataLines) == 0 {
			eventName = ""
			return nil
		}
		name := eventName
		data := strings.Join(dataLines, "\n")
		eventName = ""
		dataLines = dataLines[:0]
		if name != "terminal" {
			return nil
		}
		var parsed generationTerminal
		if err := json.Unmarshal([]byte(data), &parsed); err != nil {
			return fmt.Errorf("decode terminal event: %w", err)
		}
		if parsed.Status != "success" && parsed.Status != "error" && parsed.Status != "cancelled" {
			return fmt.Errorf("invalid terminal status %q", parsed.Status)
		}
		terminal = &parsed
		return nil
	}
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if err := dispatch(); err != nil {
				return generationTerminal{}, err
			}
			continue
		}
		if strings.HasPrefix(line, "event:") {
			eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	if err := scanner.Err(); err != nil {
		return generationTerminal{}, err
	}
	if err := dispatch(); err != nil {
		return generationTerminal{}, err
	}
	if terminal == nil {
		return generationTerminal{}, fmt.Errorf("stream ended without terminal event")
	}
	return *terminal, nil
}

// fetchChapterContent 按章节序号读取已保存章节的正文。
func (c *apiClient) fetchChapterContent(ctx context.Context, novelID string, chapterIndex int) (string, error) {
	data, err := c.doJSON(ctx, http.MethodGet, "/api/v1/novels/"+novelID+"/chapters?limit=200", nil)
	if err != nil {
		return "", err
	}
	var response struct {
		Items []struct {
			ID    string `json:"id"`
			Order int    `json:"order"`
		} `json:"items"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return "", fmt.Errorf("decode chapters: %w", err)
	}
	chapterID := ""
	for _, item := range response.Items {
		if item.Order == chapterIndex {
			chapterID = item.ID
			break
		}
	}
	if chapterID == "" {
		return "", fmt.Errorf("chapter %d not found after generation", chapterIndex)
	}
	detailData, err := c.doJSON(ctx, http.MethodGet, "/api/v1/chapters/"+chapterID, nil)
	if err != nil {
		return "", err
	}
	var detail struct {
		Item struct {
			Content string `json:"content"`
		} `json:"item"`
	}
	if err := json.Unmarshal(detailData, &detail); err != nil {
		return "", fmt.Errorf("decode chapter detail: %w", err)
	}
	return detail.Item.Content, nil
}
