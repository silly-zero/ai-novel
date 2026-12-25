package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ai-novel/studio/internal/application/usecases"
	"github.com/ai-novel/studio/internal/application/workflows"
	"github.com/ai-novel/studio/internal/domain/agents"
	"github.com/ai-novel/studio/internal/domain/events"
	"github.com/ai-novel/studio/internal/domain/memory"
	domain "github.com/ai-novel/studio/internal/domain/novel"
	"github.com/ai-novel/studio/internal/infrastructure/config"
	"github.com/ai-novel/studio/internal/infrastructure/database"
	"github.com/ai-novel/studio/internal/infrastructure/eventbus"
	"github.com/ai-novel/studio/internal/infrastructure/llm"
	"github.com/ai-novel/studio/internal/infrastructure/vectorstore"
	"github.com/ai-novel/studio/internal/interfaces/api"
)

func main() {
	if err := run(); err != nil {
		log.Printf("服务运行失败: %v", err)
		os.Exit(1)
	}
}

func openAIChatConfig(config config.ChatConfig) llm.ChatConfig {
	return llm.ChatConfig{
		APIKey:          config.APIKey,
		BaseURL:         config.BaseURL,
		Model:           config.Model,
		MaxTokens:       config.MaxTokens,
		ReasoningEffort: config.ReasoningEffort,
		Timeout:         config.Timeout,
	}
}

// derivedChatConfig 在 llm.derived 与 chat 的实际连接参数存在差异（例如独立的 api_key/base_url/model）时，
// 返回一个独立的派生模型配置；完全一致时返回 false，复用正文模型客户端。
func derivedChatConfig(chat, derived config.ChatConfig) (llm.ChatConfig, bool) {
	if strings.TrimSpace(derived.APIKey) == strings.TrimSpace(chat.APIKey) &&
		strings.TrimSpace(derived.BaseURL) == strings.TrimSpace(chat.BaseURL) &&
		strings.TrimSpace(derived.Model) == strings.TrimSpace(chat.Model) &&
		strings.EqualFold(derived.ReasoningEffort, chat.ReasoningEffort) &&
		derived.MaxTokens == chat.MaxTokens {
		return llm.ChatConfig{}, false
	}
	return openAIChatConfig(derived), true
}

func reviewerChatConfig(chat config.ChatConfig, reviewer config.ReviewerConfig) (llm.ChatConfig, bool) {
	reviewerModel := strings.TrimSpace(reviewer.Model)
	if reviewerModel == "" {
		reviewerModel = strings.TrimSpace(chat.Model)
	}
	if reviewerModel == strings.TrimSpace(chat.Model) && reviewer.Temperature == nil {
		return llm.ChatConfig{}, false
	}
	result := openAIChatConfig(chat)
	result.Model = reviewerModel
	result.Temperature = reviewer.Temperature
	return result, true
}

func run() error {
	rootCtx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	cfg, err := config.LoadConfig("configs")
	if err != nil {
		return fmt.Errorf("加载配置文件失败: %w", err)
	}

	startupCtx, cancelStartup := context.WithTimeout(rootCtx, cfg.App.StartupTimeout)
	defer cancelStartup()

	dbClient, err := database.NewClient(startupCtx, &database.PostgresConfig{
		Host:              cfg.Database.Postgres.Host,
		Port:              cfg.Database.Postgres.Port,
		User:              cfg.Database.Postgres.User,
		Password:          cfg.Database.Postgres.Password,
		DBName:            cfg.Database.Postgres.DBName,
		SSLMode:           cfg.Database.Postgres.SSLMode,
		EnableForeignKeys: cfg.Database.Postgres.EnableForeignKeys,
	})
	if err != nil {
		return fmt.Errorf("初始化数据库失败: %w", err)
	}
	defer func() {
		if closeErr := dbClient.Close(); closeErr != nil {
			log.Printf("关闭数据库失败: %v", closeErr)
		}
	}()

	eventBus := eventbus.NewInternalEventBus()

	chatConfig := cfg.LLM.Chat
	llmAdapter, err := llm.NewOpenAIAdapter(startupCtx, openAIChatConfig(chatConfig))
	if err != nil {
		return fmt.Errorf("初始化 LLM 失败: %w", err)
	}

	// 派生（记忆/角色/世界观）默认复用正文模型，但可用 llm.derived 独立配置一个 key/base_url/model，
	// 以便把派生请求与正文写作分流、或单独降低推理强度，避免世界观抽取长文本时超时。
	// 派生统一走原生 HTTP 非流式调用（PreferDirectHTTP），规避 eino 在大响应 chunked 读取上的偶发挂起。
	derivedLLM := agents.LLMService(llmAdapter)
	{
		derivedConfig, ok := derivedChatConfig(cfg.LLM.Chat, cfg.LLM.Derived)
		if !ok {
			derivedConfig = openAIChatConfig(cfg.LLM.Chat)
			// 复用正文模型参数时，max_tokens 取正文配置。
			derivedConfig.MaxTokens = cfg.LLM.Chat.MaxTokens
		}
		derivedConfig.PreferDirectHTTP = true
		derivedAdapter, derr := llm.NewOpenAIAdapter(startupCtx, derivedConfig)
		if derr != nil {
			return fmt.Errorf("初始化派生模型失败: %w", derr)
		}
		derivedLLM = derivedAdapter
	}

	embeddingConfig := cfg.LLM.Embedding
	embedder, err := llm.NewOpenAIEmbedder(startupCtx, llm.EmbeddingConfig{
		APIKey:    embeddingConfig.APIKey,
		BaseURL:   embeddingConfig.BaseURL,
		Model:     embeddingConfig.Model,
		BatchSize: embeddingConfig.BatchSize,
		Timeout:   embeddingConfig.Timeout,
	})
	if err != nil {
		return fmt.Errorf("初始化 Embedder 失败: %w", err)
	}

	vStore := vectorstore.NewEntVectorStore(dbClient.Client)

	ingestionUC := usecases.NewIngestionUseCase(derivedLLM, embedder, vStore)

	charRepo := database.NewCharacterRepository(dbClient.Client)
	charAgent := agents.NewCharacterAgent(derivedLLM, charRepo)
	charUC := usecases.NewCharacterUseCase(charAgent)

	worldRepo := database.NewWorldRepository(dbClient.Client)
	worldAgent := agents.NewWorldAgent(derivedLLM, worldRepo)
	agents.SetWorldDiagnosticHook(func(message string) { log.Printf("[World] %s", message) })
	worldUC := usecases.NewWorldUseCase(worldAgent)
	derivedRepo := database.NewDerivedTaskRepository(dbClient.Client)
	derivedOrchestrator := usecases.NewDerivedOrchestrator(derivedRepo, usecases.DerivedOrchestratorConfig{
		// 与 HTTP 侧派生预算保持一致：handler 超时使用 derived_timeout（而非正文生成超时）。
		HandlerTimeout:    cfg.App.DerivedTimeout,
		SettlementTimeout: 5 * time.Second,
	})
	for key, handler := range map[string]usecases.DerivedHandler{
		domain.DerivedHandlerMemory: func(ctx context.Context, event events.ChapterGeneratedEvent) error {
			return ingestionUC.HandleChapterGenerated(ctx, event)
		},
		domain.DerivedHandlerCharacter: func(ctx context.Context, event events.ChapterGeneratedEvent) error {
			return charUC.HandleChapterGenerated(ctx, event)
		},
		domain.DerivedHandlerWorld: func(ctx context.Context, event events.ChapterGeneratedEvent) error {
			return worldUC.HandleChapterGenerated(ctx, event)
		},
	} {
		if err := derivedOrchestrator.Register(key, handler); err != nil {
			return fmt.Errorf("注册派生处理器 %s: %w", key, err)
		}
	}

	reviewerLLM := agents.LLMService(llmAdapter)
	if reviewerConfig, ok := reviewerChatConfig(chatConfig, cfg.LLM.Reviewer); ok {
		reviewerLLM, err = llm.NewOpenAIAdapter(startupCtx, reviewerConfig)
		if err != nil {
			return fmt.Errorf("初始化 Reviewer LLM 失败: %w", err)
		}
	}

	architect := agents.NewArchitectAgent(llmAdapter)
	plot := agents.NewPlotAgent(llmAdapter)
	director := agents.NewDirectorAgent(llmAdapter)
	writer := agents.NewWriterAgent(llmAdapter)
	reviewer := agents.NewReviewerAgent(reviewerLLM)
	// 主审查模型（通常是推理模型）偶发返回空响应时，用派生模型（通常是非推理模型）兜底再审查一次，
	// 避免整章未经审查就软通过。仅当两者模型不同时才设置，避免同模型重复重试。
	reviewerModel := strings.TrimSpace(cfg.LLM.Reviewer.Model)
	if reviewerModel == "" {
		reviewerModel = strings.TrimSpace(cfg.LLM.Chat.Model)
	}
	derivedModel := strings.TrimSpace(cfg.LLM.Derived.Model)
	if derivedModel == "" {
		derivedModel = strings.TrimSpace(cfg.LLM.Chat.Model)
	}
	if derivedModel != reviewerModel {
		reviewer.WithFallback(derivedLLM)
	}
	librarian := agents.NewLibrarianAgent(llmAdapter, embedder, vStore, charRepo, worldRepo, agents.LibrarianConfig{
		SearchOptions: memory.SearchOptions{
			CandidateLimit:       cfg.RAG.CandidateLimit,
			RecentCandidateLimit: cfg.RAG.RecentCandidateLimit,
			ResultLimit:          cfg.RAG.ResultLimit,
			MinSimilarity:        cfg.RAG.MinSimilarity,
		},
		MaxQueries:         cfg.RAG.MaxQueries,
		MaxContextMemories: cfg.RAG.MaxContextMemories,
	})

	engine, err := workflows.NewWorkflowEngine(architect, plot, director, librarian, writer, reviewer, eventBus, agents.NewContinuityExtractor(llmAdapter))
	if err != nil {
		return fmt.Errorf("初始化工作流引擎失败: %w", err)
	}

	engine.SetDerivedProcessor(derivedOrchestrator)

	var localTestWG sync.WaitGroup
	if os.Getenv("AI_NOVEL_RUN_LOCAL_TEST") == "1" {
		localTestWG.Go(func() {
			generationID, genErr := agents.NewGenerationID()
			if genErr != nil {
				log.Print("[Generation] generation_id=invalid stage=admission status=error error_code=generation_failed")
				return
			}
			if _, runErr := engine.RunChapterGeneration(rootCtx, &agents.GenerationState{
				GenerationID: generationID,
				NovelID:      "test-novel-001",
				ChapterIndex: 1,
				Idea:         "一个普通的少年在山洞中捡到了一枚神秘的戒指，从此踏上了修仙之路。",
			}); runErr != nil && rootCtx.Err() == nil {
				log.Printf(
					"[Generation] generation_id=%s stage=chapter_generation status=error error_code=generation_failed",
					generationID,
				)
			}
		})
	}

	server := api.NewServer(engine, dbClient.Client, api.ServerConfig{
		ListenAddr:               cfg.App.ListenAddr,
		CorsOrigins:              cfg.App.CorsOrigins,
		MaxConcurrentGenerations: cfg.App.MaxConcurrentGenerations,
		ReadHeaderTimeout:        cfg.App.ReadHeaderTimeout,
		ReadTimeout:              cfg.App.ReadTimeout,
		WriteTimeout:             cfg.App.WriteTimeout,
		IdleTimeout:              cfg.App.IdleTimeout,
		GenerationTimeout:        cfg.App.GenerationTimeout,
		DerivedTimeout:           cfg.App.DerivedTimeout,
	})
	httpServer := server.HTTPServer()
	serveErr := make(chan error, 1)
	go func() {
		log.Printf("API Server started at http://%s", httpServer.Addr)
		serveErr <- httpServer.ListenAndServe()
	}()

	var runtimeErr error
	select {
	case <-rootCtx.Done():
	case listenErr := <-serveErr:
		if listenErr != nil && !errors.Is(listenErr, http.ErrServerClosed) {
			runtimeErr = fmt.Errorf("API Server 运行失败: %w", listenErr)
		}
		stopSignals()
	}

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), cfg.App.ShutdownTimeout)
	defer cancelShutdown()
	if shutdownErr := server.Shutdown(shutdownCtx, httpServer); shutdownErr != nil {
		runtimeErr = errors.Join(runtimeErr, fmt.Errorf("API Server 停止失败: %w", shutdownErr))
	}
	localTestDone := make(chan struct{})
	go func() {
		localTestWG.Wait()
		close(localTestDone)
	}()
	select {
	case <-localTestDone:
	case <-shutdownCtx.Done():
		runtimeErr = errors.Join(runtimeErr, fmt.Errorf("等待本地测试停止失败: %w", shutdownCtx.Err()))
	}

	return runtimeErr
}
