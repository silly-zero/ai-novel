// Package model 定义与具体模型供应商无关的通用模型错误信号。
// 作为叶子包存在，供 infrastructure/llm 与 domain/agents 共同引用，避免循环依赖。
package model

import "errors"

// ErrOutputTruncated 表示模型因 max_tokens 等原因提前结束输出（finish_reason=length）。
// 调用方通常应将其视为“可续写/可重试”，而不是正常完成。
var ErrOutputTruncated = errors.New("model output truncated")
