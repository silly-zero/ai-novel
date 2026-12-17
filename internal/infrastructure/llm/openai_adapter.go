package llm

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"

	modeldomain "github.com/ai-novel/studio/internal/domain/model"
)

// OpenAIAdapter 将 Eino 的 ChatModel 适配为领域层的 LLMService
type OpenAIAdapter struct {
	chatModel   model.ChatModel
	streamModel model.ChatModel
	retryPolicy retryPolicy

	// streamIdleTimeout 为流式读取两次 chunk 之间的最长空闲等待，<=0 时使用 attemptTimeout。
	streamIdleTimeout time.Duration

	cfg    ChatConfig
	client *http.Client
}

type ChatConfig struct {
	APIKey          string
	BaseURL         string
	Model           string
	MaxTokens       int
	Temperature     *float32
	ReasoningEffort string
	Timeout         time.Duration
	// PreferDirectHTTP 为 true 时，非流式 Generate/GenerateJSONObject 走原生 http.Client，
	// 规避 eino/go-openai 在部分网关大响应 chunked 读取上的偶发挂起（派生抽取使用）。
	//
	// 注意：Eino 路径（generate）与原生路径（directChat）必须保持语义一致——
	// 模型名、max_tokens、temperature、reasoning_effort、response_format、重试策略、
	// 错误类型（ProviderError/ModelResponseError）与 token 用量上报都要在两边同时实现。
	// 新增请求参数时两处都要改，否则派生模型会静默丢失该参数。
	PreferDirectHTTP bool
}

// newLLMHTTPClient 构建强制使用 HTTP/1.1 的客户端。
// 部分 OpenAI 兼容网关（如 DeepSeek）在 HTTP/2 下响应体读取可能长时间不结束（http2pipe 卡死），
// 而 HTTP/1.1 稳定。这里禁用 h2，避免派生/生成请求在网络层挂起。
func newLLMHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{Transport: newLLMTransport(), Timeout: timeout}
}

func newLLMTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     false,
		TLSNextProto:          map[string]func(string, *tls.Conn) http.RoundTripper{},
		DisableCompression:    true, // 强制 Accept-Encoding: identity，规避部分网关 gzip+chunked 响应体读取挂起
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
}

// newLLMStreamChatModel 为流式正文生成构建独立的 Eino ChatModel。
// 关键点：http.Client.Timeout 会覆盖整个响应体读取（包括 SSE 流），
// 单章 2500–5000 字加多次重写很容易接近或超过 chat.timeout（默认 5m），
// 一旦到点 Go 会直接取消请求并把正常生成误判为流错误。
// 因此流式客户端不设置总超时，改为：
//   - 请求级超时由上层 generation_timeout 控制；
//   - 读流空闲超时由 StreamGenerate 中每次 Recv 的 attemptTimeout 控制（单次等待上限）。
func newLLMStreamChatModel(ctx context.Context, config ChatConfig, maxTokens int) (model.ChatModel, error) {
	streamClient := &http.Client{Transport: newLLMTransport()}
	return openai.NewChatModel(ctx, &openai.ChatModelConfig{
		APIKey:          config.APIKey,
		BaseURL:         config.BaseURL,
		Model:           config.Model,
		MaxTokens:       &maxTokens,
		Temperature:     config.Temperature,
		ReasoningEffort: reasoningEffortLevel(config.ReasoningEffort),
		HTTPClient:      streamClient,
	})
}

func NewOpenAIAdapter(ctx context.Context, config ChatConfig) (*OpenAIAdapter, error) {
	maxTokens := config.MaxTokens
	httpTimeout := config.Timeout
	if httpTimeout <= 0 {
		httpTimeout = 5 * time.Minute
	}
	httpClient := newLLMHTTPClient(httpTimeout)
	cm, err := openai.NewChatModel(ctx, &openai.ChatModelConfig{
		APIKey:          config.APIKey,
		BaseURL:         config.BaseURL,
		Model:           config.Model,
		MaxTokens:       &maxTokens,
		Temperature:     config.Temperature,
		ReasoningEffort: reasoningEffortLevel(config.ReasoningEffort),
		HTTPClient:      httpClient,
		Timeout:         config.Timeout,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to init eino openai component: %w", err)
	}
	streamModel, err := newLLMStreamChatModel(ctx, config, maxTokens)
	if err != nil {
		return nil, fmt.Errorf("failed to init eino openai stream component: %w", err)
	}

	return &OpenAIAdapter{
		chatModel:   cm,
		streamModel: streamModel,
		retryPolicy: defaultRetryPolicy(),
		cfg:         config,
		client:      httpClient,
	}, nil
}

func reasoningEffortLevel(value string) openai.ReasoningEffortLevel {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "low":
		return openai.ReasoningEffortLevelLow
	case "medium":
		return openai.ReasoningEffortLevelMedium
	case "high":
		return openai.ReasoningEffortLevelHigh
	default:
		return ""
	}
}

func messagesFor(systemPrompt, userPrompt string) []*schema.Message {
	return []*schema.Message{
		schema.SystemMessage(systemPrompt),
		schema.UserMessage(userPrompt),
	}
}

// Generate 实现领域层的 agents.LLMService 接口
func (a *OpenAIAdapter) Generate(
	ctx context.Context,
	systemPrompt string,
	userPrompt string,
) (string, error) {
	if a.cfg.PreferDirectHTTP && a.client != nil {
		return a.directChat(ctx, systemPrompt, userPrompt, nil)
	}
	return a.generate(ctx, systemPrompt, userPrompt)
}

func (a *OpenAIAdapter) GenerateJSONObject(
	ctx context.Context,
	systemPrompt string,
	userPrompt string,
) (string, error) {
	responseFormat := map[string]any{"type": "json_object"}
	if a.cfg.PreferDirectHTTP && a.client != nil {
		return a.directChat(ctx, systemPrompt, userPrompt, responseFormat)
	}
	return a.generate(
		ctx,
		systemPrompt,
		userPrompt,
		openai.WithExtraFields(map[string]any{"response_format": responseFormat}),
	)
}

// attemptTimeout 限制单次模型调用的最长等待；超过此值多半是网络读取挂起，按可重试处理，避免等到外层超时。
const attemptTimeout = 90 * time.Second

// GenerateJSONText 用原生 http.Client + io.ReadAll 发起一次非流式对话请求，返回模型文本。
// 不强制 response_format，由 prompt 约束输出 JSON（用于派生抽取的数组输出）。
func (a *OpenAIAdapter) GenerateJSONText(
	ctx context.Context,
	systemPrompt string,
	userPrompt string,
) (string, error) {
	if a.client == nil || a.cfg.BaseURL == "" {
		return a.generate(ctx, systemPrompt, userPrompt)
	}
	return a.directChat(ctx, systemPrompt, userPrompt, nil)
}

// directChat 通过原生 http.Client 发起非流式对话，返回内容文本。
// responseFormat 为 nil 时不设置 response_format（避免数组被强制包成对象）。
func (a *OpenAIAdapter) directChat(
	ctx context.Context,
	systemPrompt string,
	userPrompt string,
	responseFormat map[string]any,
) (string, error) {
	payload := map[string]any{
		"model": a.cfg.Model,
		"messages": []map[string]string{
			{"role": "system", "content": systemPrompt},
			{"role": "user", "content": userPrompt},
		},
		"max_tokens": a.cfg.MaxTokens,
	}
	if responseFormat != nil {
		payload["response_format"] = responseFormat
	}
	if a.cfg.Temperature != nil {
		payload["temperature"] = *a.cfg.Temperature
	}
	if effort := strings.ToLower(strings.TrimSpace(a.cfg.ReasoningEffort)); effort != "" {
		payload["reasoning_effort"] = effort
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("encode chat request: %w", err)
	}
	endpoint := strings.TrimRight(a.cfg.BaseURL, "/") + "/chat/completions"
	return withRetry(ctx, a.retryPolicy, func() (string, error) {
		return a.doChatCompletion(ctx, endpoint, body)
	})
}

func (a *OpenAIAdapter) doChatCompletion(ctx context.Context, endpoint string, body []byte) (string, error) {
	attemptCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("build chat request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+a.cfg.APIKey)
	resp, err := a.client.Do(req)
	if err != nil {
		return "", normalizeHTTPAttemptError(ctx, "chat json text", err)
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		return "", normalizeHTTPAttemptError(ctx, "chat json text", readErr)
	}
	if resp.StatusCode != http.StatusOK {
		retryable := resp.StatusCode == 408 || resp.StatusCode == 429 || resp.StatusCode >= 500
		return "", &ProviderError{Operation: "chat json text", StatusCode: resp.StatusCode, Code: truncateForError(string(raw)), Retryable: retryable, Cause: errors.New("unexpected status")}
	}
	var parsed chatCompletionResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", &ProviderError{Operation: "chat json text decode", Retryable: true, Cause: err}
	}
	if parsed.Error != nil {
		return "", &ProviderError{Operation: "chat json text", Code: parsed.Error.Type, Cause: errors.New(parsed.Error.Message)}
	}
	if len(parsed.Choices) == 0 || strings.TrimSpace(parsed.Choices[0].Message.Content) == "" {
		return "", &ModelResponseError{}
	}
	reportHTTPUsage(ctx, parsed.Usage)
	return strings.TrimSpace(parsed.Choices[0].Message.Content), nil
}

// reportHTTPUsage 把原生 HTTP 响应里的 usage 上报到 ctx 上的用量记录器。
func reportHTTPUsage(ctx context.Context, usage *struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}) {
	if usage == nil {
		return
	}
	modeldomain.ReportUsage(ctx, modeldomain.TokenUsage{
		PromptTokens:     usage.PromptTokens,
		CompletionTokens: usage.CompletionTokens,
		TotalTokens:      usage.TotalTokens,
	})
}

// reportMessageUsage 把 eino 消息的 ResponseMeta.Usage 上报到 ctx 上的用量记录器。
func reportMessageUsage(ctx context.Context, msg *schema.Message) {
	if msg == nil || msg.ResponseMeta == nil || msg.ResponseMeta.Usage == nil {
		return
	}
	usage := msg.ResponseMeta.Usage
	modeldomain.ReportUsage(ctx, modeldomain.TokenUsage{
		PromptTokens:     usage.PromptTokens,
		CompletionTokens: usage.CompletionTokens,
		TotalTokens:      usage.TotalTokens,
	})
}

type chatCompletionResponse struct {
	Choices []struct {
		Message struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
}

func normalizeHTTPAttemptError(ctx context.Context, operation string, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	// 单次尝试超时、网络超时或读取中断均视为可重试，交由 withRetry 退避重试。
	return &ProviderError{Operation: operation, Retryable: true, Cause: err}
}

func truncateForError(value string) string {
	runes := []rune(value)
	if len(runes) > 200 {
		return string(runes[:200])
	}
	return value
}

func (a *OpenAIAdapter) generate(
	ctx context.Context,
	systemPrompt string,
	userPrompt string,
	opts ...model.Option,
) (string, error) {
	resp, err := withRetry(ctx, a.retryPolicy, func() (*schema.Message, error) {
		attemptCtx, cancelAttempt := context.WithTimeout(ctx, attemptTimeout)
		defer cancelAttempt()
		resp, err := a.chatModel.Generate(
			attemptCtx,
			messagesFor(systemPrompt, userPrompt),
			opts...,
		)
		if err := normalizeProviderError("chat generate", ctx, err); err != nil {
			// 外层 ctx 若仍存活，则本次失败来自单次尝试超时（响应体读取挂起），应视为可重试。
			if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
				return nil, &ProviderError{Operation: "chat generate", Retryable: true, Cause: err}
			}
			return nil, err
		}
		if resp == nil || strings.TrimSpace(resp.Content) == "" {
			return nil, &ModelResponseError{}
		}
		return resp, nil
	})
	if err != nil {
		return "", err
	}
	reportMessageUsage(ctx, resp)
	return resp.Content, nil
}

type streamAttemptResult struct {
	contentDelivered bool
}

// StreamGenerate 实现领域层的 agents.LLMService 接口，支持流式输出
func (a *OpenAIAdapter) StreamGenerate(
	ctx context.Context,
	systemPrompt string,
	userPrompt string,
	onChunk func(string) error,
) error {
	if onChunk == nil {
		return fmt.Errorf("openai stream callback is nil")
	}

	_, err := withRetryIf(
		ctx,
		a.retryPolicy,
		func() (streamAttemptResult, error) {
			return a.streamGenerateAttempt(ctx, systemPrompt, userPrompt, onChunk)
		},
		func(result streamAttemptResult, _ error) bool {
			return !result.contentDelivered
		},
	)
	return err
}

func (a *OpenAIAdapter) streamGenerateAttempt(
	ctx context.Context,
	systemPrompt string,
	userPrompt string,
	onChunk func(string) error,
) (streamAttemptResult, error) {
	var result streamAttemptResult
	streamModel := a.streamModel
	if streamModel == nil {
		streamModel = a.chatModel
	}
	// 用可取消的子 context 发起本次流请求：空闲超时或调用方取消时 cancel 会关闭底层
	// HTTP 响应体，保证阻塞在 Recv 的 goroutine 能真正退出。
	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()
	sr, err := streamModel.Stream(streamCtx, messagesFor(systemPrompt, userPrompt))
	if err != nil {
		return result, normalizeProviderError("chat stream start", ctx, err)
	}
	if sr == nil {
		return result, &ModelResponseError{}
	}

	var closeOnce sync.Once
	closeStream := func() {
		closeOnce.Do(sr.Close)
	}
	streamDone := make(chan struct{})
	var watcher sync.WaitGroup
	watcher.Go(func() {
		select {
		case <-ctx.Done():
			cancelStream()
			closeStream()
		case <-streamDone:
		}
	})
	defer func() {
		close(streamDone)
		cancelStream()
		closeStream()
		watcher.Wait()
	}()

	// 单条流只起一个读流 goroutine，持续 Recv 并投递到 recvCh；
	// 主循环用空闲计时器等待，避免每读一个 chunk 都新建 goroutine。
	type streamRecvResult struct {
		msg *schema.Message
		err error
	}
	recvCh := make(chan streamRecvResult, 1)
	pumpDone := make(chan struct{})
	defer close(pumpDone)
	go func() {
		for {
			msg, recvErr := sr.Recv()
			select {
			case recvCh <- streamRecvResult{msg: msg, err: recvErr}:
			case <-pumpDone:
				return
			}
			if recvErr != nil {
				return
			}
		}
	}()

	idleTimeout := a.streamIdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = attemptTimeout
	}

	var pendingContent strings.Builder
	finishReason := ""
	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return result, ctxErr
		}
		// 流式客户端不设 http.Client.Timeout（它覆盖整条 SSE 流，会误杀正常长输出），
		// 改为每次 Recv 单独限时：等待超过空闲超时无新 chunk 视为网关挂起，
		// 关闭流并按可重试错误处理。每次收到 chunk 后超时重新计时，因此不限制总生成时长。
		timer := time.NewTimer(idleTimeout)
		var (
			msg      *schema.Message
			recvErr  error
			timedOut bool
		)
		select {
		case r := <-recvCh:
			timer.Stop()
			msg, recvErr = r.msg, r.err
		case <-timer.C:
			timedOut = true
		}
		if timedOut {
			// 关闭底层流以让阻塞在 Recv 的 goroutine 退出，再按可重试的 provider 超时返回。
			closeStream()
			if ctxErr := ctx.Err(); ctxErr != nil {
				return result, ctxErr
			}
			return result, &ProviderError{
				Operation: "chat stream receive",
				Retryable: true,
				Cause:     context.DeadlineExceeded,
			}
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return result, ctxErr
		}
		if msg != nil && msg.ResponseMeta != nil && msg.ResponseMeta.FinishReason != "" {
			finishReason = msg.ResponseMeta.FinishReason
		}
		reportMessageUsage(ctx, msg)
		if msg != nil && msg.Content != "" {
			content := msg.Content
			if !result.contentDelivered {
				pendingContent.WriteString(content)
				if strings.TrimSpace(pendingContent.String()) == "" {
					content = ""
				} else {
					content = pendingContent.String()
					pendingContent.Reset()
					result.contentDelivered = true
				}
			}
			if content != "" {
				if err := onChunk(content); err != nil {
					return result, err
				}
			}
		}
		if errors.Is(recvErr, io.EOF) {
			if !result.contentDelivered {
				return result, &ModelResponseError{}
			}
			// finish_reason=length 表示模型因 max_tokens 提前截断，不能当作正常完成；
			// 由上层决定补写或失败，避免把半句话正文当成完整章节保存。
			if strings.EqualFold(finishReason, "length") {
				return result, modeldomain.ErrOutputTruncated
			}
			return result, nil
		}
		if recvErr != nil {
			return result, normalizeProviderError("chat stream receive", ctx, recvErr)
		}
	}
}
