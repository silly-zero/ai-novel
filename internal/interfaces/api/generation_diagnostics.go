package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ai-novel/studio/ent"
	"github.com/ai-novel/studio/internal/application/workflows"
	"github.com/ai-novel/studio/internal/domain/agents"
	modeldomain "github.com/ai-novel/studio/internal/domain/model"
	llminfra "github.com/ai-novel/studio/internal/infrastructure/llm"
)

const generationSSEWriteTimeout = 15 * time.Second

type generationSSEWriter struct {
	writer       http.ResponseWriter
	controller   *http.ResponseController
	terminalSent bool
}

func newGenerationSSEWriter(
	writer http.ResponseWriter,
	controller *http.ResponseController,
) *generationSSEWriter {
	return &generationSSEWriter{writer: writer, controller: controller}
}

func (w *generationSSEWriter) send(event string, payload any) error {
	if err := w.controller.SetWriteDeadline(time.Now().Add(generationSSEWriteTimeout)); err != nil &&
		!errors.Is(err, http.ErrNotSupported) {
		return err
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if _, err = fmt.Fprintf(
		w.writer,
		"event: %s\ndata: %s\n\n",
		event,
		data,
	); err != nil {
		return err
	}
	if err := w.controller.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return err
	}
	return nil
}

func (w *generationSSEWriter) terminal(result generationResult) error {
	if w.terminalSent {
		return errors.New("generation terminal already sent")
	}
	w.terminalSent = true
	return w.send("terminal", result)
}

var generationDiagnosticStages = map[string]bool{
	"admission":             true,
	"context_preparation":   true,
	"chapter_generation":    true,
	"continuity_extraction": true,
	"persistence":           true,
	"derived_processing":    true,
	"terminal_delivery":     true,
}

var generationDiagnosticStatuses = map[string]bool{
	"started":   true,
	"success":   true,
	"error":     true,
	"cancelled": true,
	"rejected":  true,
}

var generationDiagnosticErrorCodes = map[string]bool{
	"generation_cancelled":        true,
	"generation_timeout":          true,
	"generation_protocol_error":   true,
	"provider_busy":               true,
	"provider_error":              true,
	"outline_validation_failed":   true,
	"context_preparation_failed":  true,
	"review_failed":               true,
	"review_protocol_error":       true,
	"chapter_changed":             true,
	"derived_processing_failed":   true,
	"generation_failed":           true,
	"terminal_delivery_failed":    true,
	"write_deadline_clear_failed": true,
}

var generationDiagnosticIssueCodes = map[string]bool{
	"invalid_chapter_index":                  true,
	"current_chapter_missing":                true,
	"current_chapter_duplicate":              true,
	"current_event_blank":                    true,
	"current_event_oversized":                true,
	"invalid_outline_range":                  true,
	"generated_outline_malformed_line":       true,
	"generated_outline_invalid_chapter":      true,
	"generated_outline_chapter_out_of_range": true,
	"generated_outline_chapter_out_of_order": true,
	"generated_outline_duplicate_chapter":    true,
	"generated_outline_blank_event":          true,
	"generated_outline_oversized_event":      true,
	"generated_outline_missing_chapter":      true,
	"outline_plan_empty":                     true,
	"existing_outline_range_overlap":         true,
	"empty_model_response":                   true,
	"structured_response_invalid":            true,
	"content_too_short":                      true,
	"invalid_utf8":                           true,
	"control_character":                      true,
	"prompt_label_leak":                      true,
	"adjacent_repeated_paragraph":            true,
	"reviewer_empty_draft":                   true,
	"reviewer_json_shape_type":               true,
	"reviewer_required_field":                true,
	"reviewer_array_structure":               true,
	"reviewer_evidence_head":                 true,
	"reviewer_evidence_tail":                 true,
	"reviewer_evidence_draft_support":        true,
	"reviewer_evidence_draft_violation":      true,
	"reviewer_evidence_span":                 true,
	"reviewer_critique_missing":              true,
	"reviewer_nullability":                   true,
	"reviewer_evidence_empty":                true,
	"reviewer_evidence_too_long":             true,
}

var generationDiagnosticReviewAreas = map[string]bool{
	"contract_goal":                  true,
	"contract_must_happen":           true,
	"contract_end_state":             true,
	"mainline_current_event":         true,
	"contract_must_not_happen":       true,
	"canon_conflict":                 true,
	"mainline_next_early_completion": true,
	"cross_chapter_repeat":           true,
}

type safeGenerationDiagnosticCoder interface {
	SafeDiagnosticCode() string
}

type safeGenerationReviewAreaCoder interface {
	SafeReviewArea() string
}

func logGenerationDiagnostic(
	generationID string,
	stage string,
	status string,
	errorCode string,
	diagnosticErr error,
) {
	if !generationDiagnosticStages[stage] {
		stage = "admission"
	}
	if !generationDiagnosticStatuses[status] {
		status = "error"
	}
	if errorCode != "" && !generationDiagnosticErrorCodes[errorCode] {
		errorCode = "generation_failed"
	}
	providerStatus := generationProviderStatus(diagnosticErr)
	workflowStage := ""
	var stageErr *workflows.WorkflowStageError
	if errors.As(diagnosticErr, &stageErr) {
		switch stageErr.Stage {
		case workflows.WorkflowStageArchitect,
			workflows.WorkflowStagePlot,
			workflows.WorkflowStageDirector,
			workflows.WorkflowStageLibrarian,
			workflows.WorkflowStageWriter,
			workflows.WorkflowStageReviewer:
			workflowStage = string(stageErr.Stage)
		}
	}

	issueCode := ""
	var diagnosticCoder safeGenerationDiagnosticCoder
	if errors.As(diagnosticErr, &diagnosticCoder) {
		diagnosticCode := diagnosticCoder.SafeDiagnosticCode()
		if generationDiagnosticIssueCodes[diagnosticCode] {
			issueCode = diagnosticCode
		}
	}

	reviewArea := ""
	if workflowStage == string(workflows.WorkflowStageReviewer) &&
		(issueCode == "reviewer_evidence_draft_support" ||
			issueCode == "reviewer_evidence_draft_violation" ||
			errorCode == "review_failed") {
		var areaCoder safeGenerationReviewAreaCoder
		if errors.As(diagnosticErr, &areaCoder) {
			area := areaCoder.SafeReviewArea()
			if generationDiagnosticReviewAreas[area] {
				reviewArea = area
			}
		}
	}

	fields := fmt.Sprintf(
		"[Generation] generation_id=%s stage=%s status=%s",
		sanitizeGenerationDiagnosticID(generationID),
		stage,
		status,
	)
	if errorCode != "" {
		fields += " error_code=" + errorCode
	}
	if providerStatus != 0 {
		fields += " provider_status=" + strconv.Itoa(providerStatus)
	}
	if workflowStage != "" {
		fields += " workflow_stage=" + workflowStage
	}
	if issueCode != "" {
		fields += " issue_code=" + issueCode
	}
	if reviewArea != "" {
		fields += " review_area=" + reviewArea
	}
	log.Print(fields)
}

// logReviewDegraded 记录一次“审查结构化协议失败被软通过”的降级事件：
// 正文已按通过处理，但实际没有经过模型质量审查，便于事后排查生成质量波动。
func logReviewDegraded(generationID, reason string) {
	fields := fmt.Sprintf(
		"[Generation] generation_id=%s stage=chapter_generation status=success review_degraded=true",
		sanitizeGenerationDiagnosticID(generationID),
	)
	if reason = strings.TrimSpace(reason); reason != "" {
		fields += " review_degraded_reason=" + reason
	}
	log.Print(fields)
}

func sanitizeGenerationDiagnosticID(generationID string) string {
	if generationID == "" || len(generationID) > 64 {
		return "invalid"
	}
	for _, char := range generationID {
		if (char < 'a' || char > 'z') &&
			(char < 'A' || char > 'Z') &&
			(char < '0' || char > '9') &&
			char != '-' && char != '_' {
			return "invalid"
		}
	}
	return generationID
}

func generationProviderStatus(err error) int {
	var providerErr *llminfra.ProviderError
	if errors.As(err, &providerErr) && providerErr.StatusCode >= 100 && providerErr.StatusCode <= 599 {
		return providerErr.StatusCode
	}
	return 0
}

type contextPreparationError struct {
	cause error
}

func (e *contextPreparationError) Error() string {
	return "context preparation failed"
}

func (e *contextPreparationError) Unwrap() error {
	return e.cause
}

func publicGenerationError(err error) (string, string) {
	if errors.Is(err, errGenerationCancelled) || errors.Is(err, context.Canceled) {
		return "generation_cancelled", "生成已取消"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "generation_timeout", "生成超时，请稍后重试"
	}
	if errors.Is(err, errGenerationProtocol) {
		return "generation_protocol_error", "生成连接协议异常"
	}
	if errors.Is(err, errGenerationChapterChanged) {
		return "chapter_changed", "章节在生成期间已被修改，未覆盖现有内容"
	}
	if errors.Is(err, errGenerationMissingSource) {
		return "outline_validation_failed", "缺少小说想法或大纲，请先填写后再生成"
	}
	if errors.Is(err, errGenerationNovelNotFound) {
		return "generation_failed", "小说不存在，无法生成"
	}
	var providerErr *llminfra.ProviderError
	if errors.As(err, &providerErr) {
		if providerErr.Retryable {
			return "provider_busy", "模型服务繁忙，请稍后重试"
		}
		return "provider_error", "模型服务请求失败，请检查配置后重试"
	}
	var contextErr *contextPreparationError
	if errors.As(err, &contextErr) {
		return "context_preparation_failed", "上下文准备失败，请重试"
	}
	if errors.Is(err, errChapterTooLongToSplit) {
		return "chapter_too_long", "正文过长，无法自动拆章，请改用连续写作模式或缩短内容后重试"
	}
	if errors.Is(err, workflows.ErrReviewRetryLimit) {
		return "review_failed", "正文审查未通过，请重试"
	}
	var stageErr *workflows.WorkflowStageError
	if errors.As(err, &stageErr) {
		switch stageErr.Stage {
		case workflows.WorkflowStageArchitect,
			workflows.WorkflowStagePlot,
			workflows.WorkflowStageDirector,
			workflows.WorkflowStageLibrarian:
			return "context_preparation_failed", "上下文准备失败，请重试"
		case workflows.WorkflowStageReviewer:
			return "review_protocol_error", "审查响应异常，请稍后重试"
		}
	}
	return "generation_failed", "生成失败，请重试"
}

// recordNovelUsage 把一次生成/改写的 token 用量累加到小说级统计，用于展示成本。
// 失败不阻断生成终态，只记录诊断日志。
func (s *Server) recordNovelUsage(ctx context.Context, novelID int, usage *modeldomain.TokenUsage) {
	if s == nil || s.db == nil || usage == nil || novelID <= 0 {
		return
	}
	if usage.TotalTokens == 0 && usage.PromptTokens == 0 && usage.CompletionTokens == 0 {
		return
	}
	writeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	upd := s.db.Novel.UpdateOneID(novelID)
	if usage.PromptTokens > 0 {
		upd.AddTotalPromptTokens(usage.PromptTokens)
	}
	if usage.CompletionTokens > 0 {
		upd.AddTotalCompletionTokens(usage.CompletionTokens)
	}
	if usage.TotalTokens > 0 {
		upd.AddTotalTokens(usage.TotalTokens)
	}
	if _, err := upd.Save(writeCtx); err != nil && !ent.IsNotFound(err) {
		log.Printf("[Usage] failed to record novel token usage: novel_id=%d err=%v", novelID, err)
	}
}

// recordGenerationHistory 把一次生成/改写的终态写入生成历史表，供工作台展示最近失败原因。
// 尽力而为：失败只记录日志，不阻断生成流程。
func (s *Server) recordGenerationHistory(ctx context.Context, novelID int, kind string, result generationResult) {
	if s == nil || s.db == nil || novelID <= 0 || result.GenerationID == "" {
		return
	}
	writeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	create := s.db.GenerationRecord.Create().
		SetNovelID(strconv.Itoa(novelID)).
		SetGenerationID(result.GenerationID).
		SetKind(kind).
		SetStatus(string(result.Status)).
		SetMessage(historyMessage(result)).
		SetErrorCode(result.ErrorCode)
	if result.Usage != nil {
		create.
			SetPromptTokens(result.Usage.PromptTokens).
			SetCompletionTokens(result.Usage.CompletionTokens).
			SetTotalTokens(result.Usage.TotalTokens)
	}
	if _, err := create.Save(writeCtx); err != nil {
		log.Printf("[Generation] failed to record generation history: novel_id=%d generation_id=%s err=%v", novelID, result.GenerationID, err)
	}
}

// historyMessage 把终态 message 与审查提示合并成写入生成历史的简短说明：
// 成功且通过审查的记录保持“生成完成”，审查未通过但仍保存的记录保留提示，便于事后排查。
func historyMessage(result generationResult) string {
	if result.ReviewWarning != "" {
		if result.Message != "" && result.Message != result.ReviewWarning {
			return result.Message
		}
		return result.ReviewWarning
	}
	if result.Status == generationStatusSuccess {
		return "生成完成"
	}
	return result.Message
}

// usageSnapshot 把记录器的累计用量转成可序列化结果；全为 0（未上报 usage）时返回 nil，避免无意义的字段。
func usageSnapshot(recorder *modeldomain.UsageRecorder) *modeldomain.TokenUsage {
	if recorder == nil {
		return nil
	}
	usage := recorder.Snapshot()
	if usage.TotalTokens == 0 && usage.PromptTokens == 0 && usage.CompletionTokens == 0 {
		return nil
	}
	return &usage
}

func classifyGenerationResult(
	generationID string,
	cause error,
	runErr error,
	finalState *agents.GenerationState,
) generationResult {
	if runErr == nil && finalState != nil &&
		!errors.Is(cause, errGenerationCancelled) &&
		!errors.Is(cause, errGenerationProtocol) &&
		!errors.Is(cause, context.DeadlineExceeded) {
		cause = nil
	}
	switch {
	case errors.Is(cause, errGenerationCancelled):
		return generationResult{GenerationID: generationID, Status: generationStatusCancelled, Message: "生成已取消", ErrorCode: "generation_cancelled"}
	case cause != nil:
		code, message := publicGenerationError(cause)
		return generationResult{GenerationID: generationID, Status: generationStatusError, Message: message, ErrorCode: code}
	case runErr != nil:
		code, message := publicGenerationError(runErr)
		return generationResult{GenerationID: generationID, Status: generationStatusError, Message: message, ErrorCode: code}
	case finalState == nil:
		return generationResult{GenerationID: generationID, Status: generationStatusError, Message: "生成失败，请重试", ErrorCode: "generation_failed"}
	default:
		result := generationResult{
			GenerationID: generationID,
			Status:       generationStatusSuccess,
			Message:      "生成完成",
		}
		if reviewWarning := reviewExhaustedWarning(finalState); reviewWarning != "" {
			result.Message = reviewWarning
			result.ReviewWarning = reviewWarning
		}
		return result
	}
}

// reviewExhaustedWarning 在审查重试耗尽但仍保存正文、或审查结构化协议失败被软通过时，
// 生成一条面向用户的提示，说明正文已保存但没有通过最终审查，便于用户前往编辑页人工检查。
// 不暴露审查员的原始 critique（可能包含正文内容或模型输出），只使用固定的安全区域描述。
func reviewExhaustedWarning(state *agents.GenerationState) string {
	if state == nil {
		return ""
	}
	// 审查结构化协议失败被软通过：正文已保存但实际没有经过模型质量审查，必须明确提示，不能静默放行。
	if state.ReviewDegraded {
		return "正文已保存，但未经模型审查（审查结果格式异常），建议人工检查"
	}
	if !state.SaveEligible || state.IsApproved {
		return ""
	}
	area := reviewAreaLabel(state.ReviewFailureArea)
	if area == "" {
		return "正文已保存，但未通过最终审查，建议人工检查"
	}
	return "正文已保存，但未通过最终审查（" + area + "），建议人工检查"
}

// reviewAreaLabel 把固定的安全区域码转换为用户可读的简短描述。
func reviewAreaLabel(area string) string {
	switch area {
	case "contract_goal":
		return "未达到本章目标"
	case "contract_must_happen":
		return "缺少必须发生的情节"
	case "contract_end_state":
		return "章尾状态不符"
	case "contract_must_not_happen":
		return "出现禁止发生的情节"
	case "mainline_current_event":
		return "未推进本章主线事件"
	case "mainline_next_early_completion":
		return "提前完成了下一章事件"
	case "canon_conflict":
		return "与角色/世界账本冲突"
	case "cross_chapter_repeat":
		return "与最近章节大段重复"
	default:
		return ""
	}
}
