package main

import (
	"testing"
	"time"

	"github.com/ai-novel/studio/internal/infrastructure/config"
)

func TestReviewerChatConfig(t *testing.T) {
	chat := config.ChatConfig{
		APIKey:    "secret",
		BaseURL:   "https://example.test/v1",
		Model:     "default-model",
		MaxTokens: 4096,
		Timeout:   2 * time.Minute,
	}

	for _, reviewer := range []config.ReviewerConfig{
		{},
		{Model: "   "},
		{Model: "default-model"},
		{Model: " default-model "},
	} {
		if got, ok := reviewerChatConfig(chat, reviewer); ok || got.Model != "" {
			t.Fatalf("reviewerChatConfig(%#v) = %#v, %v; want reuse", reviewer, got, ok)
		}
	}

	got, ok := reviewerChatConfig(chat, config.ReviewerConfig{Model: " reviewer-model "})
	if !ok {
		t.Fatal("different reviewer model reused default adapter")
	}
	if got.APIKey != chat.APIKey || got.BaseURL != chat.BaseURL ||
		got.Model != "reviewer-model" || got.MaxTokens != chat.MaxTokens ||
		got.Timeout != chat.Timeout || got.Temperature != nil {
		t.Fatalf("reviewer config = %#v", got)
	}

	temperature := float32(0)
	got, ok = reviewerChatConfig(chat, config.ReviewerConfig{Temperature: &temperature})
	if !ok || got.Model != chat.Model || got.Temperature == nil || *got.Temperature != 0 {
		t.Fatalf("zero-temperature reviewer config = %#v, %v", got, ok)
	}
}

func TestDerivedChatConfig(t *testing.T) {
	chat := config.ChatConfig{
		APIKey:          "secret",
		BaseURL:         "https://example.test/v1",
		Model:           "default-model",
		MaxTokens:       8192,
		ReasoningEffort: "low",
		Timeout:         2 * time.Minute,
	}

	// 完全一致时复用正文客户端。
	if got, ok := derivedChatConfig(chat, chat); ok || got.Model != "" {
		t.Fatalf("identical derived config = %#v, %v; want reuse", got, ok)
	}

	// 独立 api_key 时走独立客户端，其余字段沿用。
	derived := chat
	derived.APIKey = "derived-secret"
	got, ok := derivedChatConfig(chat, derived)
	if !ok {
		t.Fatal("distinct derived api_key reused default adapter")
	}
	if got.APIKey != "derived-secret" || got.Model != chat.Model || got.ReasoningEffort != chat.ReasoningEffort {
		t.Fatalf("derived config = %#v", got)
	}

	// reasoning_effort 差异也应触发独立客户端。
	derived = chat
	derived.ReasoningEffort = "medium"
	if _, ok := derivedChatConfig(chat, derived); !ok {
		t.Fatal("different derived reasoning_effort reused default adapter")
	}
}
