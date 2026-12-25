package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ai-novel/studio/ent"
	"github.com/ai-novel/studio/ent/chapter"
	"github.com/ai-novel/studio/ent/chapterderivedtask"
	"github.com/ai-novel/studio/ent/character"
	"github.com/ai-novel/studio/ent/characterstateversion"
	"github.com/ai-novel/studio/ent/memoryentry"
	"github.com/ai-novel/studio/ent/novel"
	"github.com/ai-novel/studio/ent/outlinephase"
	"github.com/ai-novel/studio/ent/relationship"
	"github.com/ai-novel/studio/ent/relationshipstateversion"
	"github.com/ai-novel/studio/ent/worldsetting"
	"github.com/ai-novel/studio/ent/worldstateversion"
	"github.com/ai-novel/studio/internal/application/workflows"
	"github.com/ai-novel/studio/internal/domain/agents"
	modeldomain "github.com/ai-novel/studio/internal/domain/model"
	domain "github.com/ai-novel/studio/internal/domain/novel"
	databaseinfra "github.com/ai-novel/studio/internal/infrastructure/database"
	llminfra "github.com/ai-novel/studio/internal/infrastructure/llm"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

type generationEngine interface {
	PrepareContext(context.Context, *agents.GenerationState) (*agents.GenerationState, error)
	PrepareOutline(context.Context, *agents.GenerationState) (*agents.GenerationState, error)
	RunChapterGeneration(context.Context, *agents.GenerationState) (*agents.GenerationState, error)
	PublishChapterGenerated(context.Context, *agents.GenerationState) error
	ExtractContinuity(context.Context, *agents.GenerationState) (*agents.GenerationState, error)
}

func (s *Server) finalizeDerivedAfterPublish(
	ctx context.Context,
	chapterID int,
	generationID string,
	publishErr error,
) error {
	if s.db == nil {
		return publishErr
	}
	row, err := s.db.Chapter.Get(ctx, chapterID)
	if err != nil {
		return errors.Join(publishErr, err)
	}
	if row.DerivedGenerationID != generationID {
		return errors.Join(publishErr, errGenerationChapterChanged)
	}
	if s.derivedTasks != nil {
		tasks, taskErr := s.derivedTasks.List(ctx, chapterID, generationID)
		if taskErr != nil {
			return errors.Join(publishErr, taskErr)
		}
		if len(tasks) > 0 {
			if _, reconcileErr := s.derivedTasks.Reconcile(ctx, chapterID, generationID); reconcileErr != nil {
				return errors.Join(publishErr, reconcileErr)
			}
			row, err = s.db.Chapter.Get(ctx, chapterID)
			if err != nil {
				return errors.Join(publishErr, err)
			}
			if row.DerivedGenerationID != generationID {
				return errors.Join(publishErr, errGenerationChapterChanged)
			}
			if publishErr != nil {
				return publishErr
			}
			if row.DerivedStatus != string(domain.DerivedStatusReady) {
				return fmt.Errorf("derived tasks incomplete: %s", row.DerivedStatus)
			}
			return nil
		}
	}
	if row.DerivedStatus != string(domain.DerivedStatusPending) {
		if row.DerivedStatus == string(domain.DerivedStatusReady) && publishErr == nil {
			return nil
		}
		return publishErr
	}
	status := domain.DerivedStatusReady
	if publishErr != nil {
		status = domain.DerivedStatusFailed
	}
	return errors.Join(publishErr, setChapterDerivedStatus(ctx, s.db, chapterID, generationID, status))
}

func (s *Server) setChapterDerivedStatus(
	ctx context.Context,
	chapterID int,
	generationID string,
	status domain.DerivedStatus,
) error {
	if s.db == nil {
		return nil
	}
	return setChapterDerivedStatus(ctx, s.db, chapterID, generationID, status)
}

func setChapterDerivedStatus(
	ctx context.Context,
	client *ent.Client,
	chapterID int,
	generationID string,
	status domain.DerivedStatus,
) error {
	if chapterID <= 0 || strings.TrimSpace(generationID) == "" {
		return errors.New("invalid derived status target")
	}
	_, err := client.Chapter.UpdateOneID(chapterID).Where(
		chapter.DerivedStatusEQ(string(domain.DerivedStatusPending)),
		chapter.DerivedGenerationIDEQ(generationID),
	).SetDerivedStatus(string(status)).Save(ctx)
	if ent.IsNotFound(err) {
		return errGenerationChapterChanged
	}
	return err
}

type activeGeneration struct {
	generationID string
	ctx          context.Context
	cancel       context.CancelCauseFunc
	finished     bool
}

type generationGuard struct {
	mu       sync.Mutex
	active   map[int]activeGeneration
	mutating map[int]bool
}

func newGenerationGuard() *generationGuard {
	return &generationGuard{active: make(map[int]activeGeneration), mutating: make(map[int]bool)}
}

func (g *generationGuard) acquireMutation(novelID int) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, active := g.active[novelID]; active || g.mutating[novelID] {
		return false
	}
	g.mutating[novelID] = true
	return true
}

func (g *generationGuard) releaseMutation(novelID int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.mutating, novelID)
}

func (g *generationGuard) acquire(
	novelID int,
	generationID string,
	ctx context.Context,
	cancel context.CancelCauseFunc,
) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, exists := g.active[novelID]; exists || g.mutating[novelID] {
		return false
	}
	g.active[novelID] = activeGeneration{
		generationID: generationID,
		ctx:          ctx,
		cancel:       cancel,
	}
	return true
}

func (g *generationGuard) cancel(
	novelID int,
	generationID string,
	cause error,
) generationCancelResult {
	g.mu.Lock()
	defer g.mu.Unlock()

	active, exists := g.active[novelID]
	if !exists {
		return generationCancelNotFound
	}
	if active.generationID != generationID {
		return generationCancelConflict
	}
	if active.finished {
		return generationCancelConflict
	}
	active.cancel(cause)
	return generationCancelAccepted
}

func (g *generationGuard) finish(
	novelID int,
	generationID string,
) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	active, exists := g.active[novelID]
	if !exists || active.generationID != generationID {
		return nil
	}
	active.finished = true
	g.active[novelID] = active
	return context.Cause(active.ctx)
}

func (g *generationGuard) release(novelID int, generationID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	active, exists := g.active[novelID]
	if !exists || active.generationID != generationID {
		return
	}
	delete(g.active, novelID)
}

type generationCancelResult int

const (
	generationCancelAccepted generationCancelResult = iota
	generationCancelNotFound
	generationCancelConflict
)

var (
	errGenerationCancelled = errors.New("generation cancelled by user")
	errGenerationProtocol  = errors.New("invalid generation stream event")
	// errGenerationNovelNotFound / errGenerationMissingSource 用于 SSE start 之后的前置校验失败；
	// 此时响应头已按 text/event-stream 写出，只能通过 terminal 事件告知客户端。
	errGenerationNovelNotFound = errors.New("generation novel not found")
	errGenerationMissingSource = errors.New("outline and idea are both missing")
)

type ServerConfig struct {
	ListenAddr               string
	CorsOrigins              []string
	MaxConcurrentGenerations int
	ReadHeaderTimeout        time.Duration
	ReadTimeout              time.Duration
	WriteTimeout             time.Duration
	IdleTimeout              time.Duration
	GenerationTimeout        time.Duration
	// DerivedTimeout 是章节保存后派生处理（记忆/角色/世界观）的独立超时预算，
	// 不与正文生成共享 GenerationTimeout，避免正文耗时较长时派生被提前截断。
	// <=0 时回落到 GenerationTimeout。
	DerivedTimeout time.Duration
}

// derivedTimeout 返回派生处理的有效预算：DerivedTimeout<=0 时回落到 GenerationTimeout。
func (c ServerConfig) derivedTimeout() time.Duration {
	if c.DerivedTimeout > 0 {
		return c.DerivedTimeout
	}
	return c.GenerationTimeout
}

func defaultServerConfig() ServerConfig {
	return ServerConfig{
		ListenAddr:               "127.0.0.1:8081",
		CorsOrigins:              []string{"http://localhost:5173", "http://127.0.0.1:5173"},
		MaxConcurrentGenerations: 2,
		ReadHeaderTimeout:        5 * time.Second,
		ReadTimeout:              15 * time.Second,
		WriteTimeout:             30 * time.Second,
		IdleTimeout:              60 * time.Second,
		GenerationTimeout:        30 * time.Minute,
		DerivedTimeout:           15 * time.Minute,
	}
}

type modelCapacity struct {
	mu      sync.Mutex
	closing bool
	slots   chan struct{}
	active  sync.WaitGroup
}

func newModelCapacity(limit int) *modelCapacity {
	return &modelCapacity{slots: make(chan struct{}, limit)}
}

func (c *modelCapacity) tryAcquire() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return false
	}
	select {
	case c.slots <- struct{}{}:
		c.active.Add(1)
		return true
	default:
		return false
	}
}

func (c *modelCapacity) release() {
	<-c.slots
	c.active.Done()
}

func (c *modelCapacity) closeAndWait(ctx context.Context) error {
	c.mu.Lock()
	c.closing = true
	c.mu.Unlock()
	done := make(chan struct{})
	go func() {
		c.active.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type Server struct {
	engine          generationEngine
	db              *ent.Client
	derivedTasks    domain.DerivedTaskRepository
	chapterStore    generationChapterStore
	router          *chi.Mux
	generationGuard *generationGuard
	config          ServerConfig
	corsOrigins     map[string]struct{}
	modelCapacity   *modelCapacity
	lifecycleCtx    context.Context
	cancelLifecycle context.CancelFunc
}

func NewServer(engine *workflows.WorkflowEngine, db *ent.Client, configs ...ServerConfig) *Server {
	var engineAdapter generationEngine
	if engine != nil {
		engineAdapter = engine
	}
	return newServerWithConfig(engineAdapter, db, firstServerConfig(configs))
}

func firstServerConfig(configs []ServerConfig) ServerConfig {
	if len(configs) == 0 {
		return defaultServerConfig()
	}
	return configs[0]
}

func newServer(engine generationEngine, db *ent.Client) *Server {
	return newServerWithConfig(engine, db, defaultServerConfig())
}

func newServerWithConfig(engine generationEngine, db *ent.Client, cfg ServerConfig) *Server {
	lifecycleCtx, cancelLifecycle := context.WithCancel(context.Background())
	origins := make(map[string]struct{}, len(cfg.CorsOrigins))
	for _, origin := range cfg.CorsOrigins {
		origins[origin] = struct{}{}
	}
	s := &Server{
		engine:          engine,
		db:              db,
		derivedTasks:    nil,
		router:          chi.NewRouter(),
		generationGuard: newGenerationGuard(),
		config:          cfg,
		corsOrigins:     origins,
		modelCapacity:   newModelCapacity(cfg.MaxConcurrentGenerations),
		lifecycleCtx:    lifecycleCtx,
		cancelLifecycle: cancelLifecycle,
	}
	if db != nil {
		s.chapterStore = &entGenerationChapterStore{client: db}
		s.derivedTasks = databaseinfra.NewDerivedTaskRepository(db)
	}

	s.router.Use(middleware.Logger)
	s.router.Use(middleware.Recoverer)
	s.router.Use(s.corsMiddleware)
	s.router.Use(s.lifecycleMiddleware)
	s.router.Options("/*", s.HandleOptions)

	s.router.Get("/api/v1/novels", s.HandleListNovels)
	s.router.Post("/api/v1/novels", s.HandleCreateNovel)
	s.router.Get("/api/v1/novels/{id}", s.HandleGetNovel)
	s.router.Put("/api/v1/novels/{id}", s.HandleUpdateNovel)
	s.router.Delete("/api/v1/novels/{id}", s.HandleDeleteNovel)
	s.router.Get("/api/v1/novels/{id}/chapters", s.HandleListChapters)
	s.router.Get("/api/v1/novels/{id}/generation-history", s.HandleListGenerationHistory)
	s.router.Get("/api/v1/novels/{id}/export", s.HandleExportNovel)
	s.router.Get("/api/v1/novels/{id}/outline", s.HandleGetOutline)
	s.router.Post("/api/v1/novels/{id}/outline/phases", s.HandleCreateOutlinePhase)
	s.router.Patch("/api/v1/novels/{id}/outline/phases/{phase_id}", s.HandlePatchOutlinePhase)
	s.router.Delete("/api/v1/novels/{id}/outline/phases/{phase_id}", s.HandleDeleteOutlinePhase)
	s.router.Post("/api/v1/novels/{id}/outline/phases/{phase_id}/reorder", s.HandleReorderOutlinePhase)
	s.router.Post("/api/v1/novels/{id}/chapters", s.HandleCreateChapter)
	s.router.Get("/api/v1/chapters/{id}", s.HandleGetChapter)
	s.router.Put("/api/v1/chapters/{id}", s.HandleUpdateChapter)
	s.router.Delete("/api/v1/chapters/{id}", s.HandleDeleteChapter)
	s.router.Post("/api/v1/chapters/{id}/derived/retry", s.HandleRetryChapterDerived)
	s.router.Post("/api/v1/chapters/{id}/revise", s.HandleReviseChapter)
	s.router.Post("/api/v1/novel/generate", s.HandleGenerateChapter)
	s.router.Post("/api/v1/novel/generate-event", func(w http.ResponseWriter, r *http.Request) {
		request, err := decodeGenerateChapterRequest(w, r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		request, err = normalizeGenerateChapterRequest(request)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.HandleGenerateEvent(w, r, request)
	})
	s.router.Post("/api/v1/novels/{id}/generate/cancel", s.HandleCancelGeneration)
	s.router.Post("/api/v1/novel/preview-context", s.HandlePreviewContext)
	s.router.Get("/api/v1/novels/{id}/codex", s.HandleGetCodex)
	s.router.Post("/api/v1/novels/{id}/characters", s.HandleCreateCodexCharacter)
	s.router.Patch("/api/v1/novels/{id}/characters/{character_id}", s.HandlePatchCodexCharacter)
	s.router.Post("/api/v1/novels/{id}/world-settings", s.HandleCreateCodexWorldSetting)
	s.router.Patch("/api/v1/novels/{id}/world-settings/{setting_id}", s.HandlePatchCodexWorldSetting)
	s.router.Post("/api/v1/novels/{id}/relationships", s.HandleCreateCodexRelationship)
	s.router.Patch("/api/v1/novels/{id}/relationships/{relationship_id}", s.HandlePatchCodexRelationship)
	s.router.Delete("/api/v1/novels/{id}/relationships/{relationship_id}", s.HandleDeleteCodexRelationship)
	s.router.Patch("/api/v1/novels/{id}/memories/{memory_id}", s.HandlePatchCodexMemory)
	s.router.Delete("/api/v1/novels/{id}/memories/{memory_id}", s.HandleDeleteCodexMemory)

	return s
}

type NovelSummary struct {
	ID          string   `json:"id"`
	Title       string   `json:"title"`
	Description string   `json:"description,omitempty"`
	Status      string   `json:"status"`
	Tags        []string `json:"tags,omitempty"`
	// 累计 token 用量，用于在列表展示成本。
	TotalTokens int       `json:"total_tokens"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

type NovelDetail struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
	Idea        string `json:"idea,omitempty"`
	Outline     string `json:"outline,omitempty"`
	StylePrompt string `json:"style_prompt,omitempty"`
	// 累计 token 用量，用于展示成本。
	TotalPromptTokens     int       `json:"total_prompt_tokens"`
	TotalCompletionTokens int       `json:"total_completion_tokens"`
	TotalTokens           int       `json:"total_tokens"`
	Status                string    `json:"status"`
	Tags                  []string  `json:"tags,omitempty"`
	CreatedAt             time.Time `json:"created_at"`
	UpdatedAt             time.Time `json:"updated_at"`
}

const maxDerivedAPIErrorRunes = 1000

var derivedSecretPattern = regexp.MustCompile(`(?i)["']?\b(?:generation_id|lease_token|task_id)\b["']?\s*[:=]\s*["']?[^"'\s,;}]+["']?`)

type ChapterItem struct {
	ID               string    `json:"id"`
	NovelID          string    `json:"novel_id"`
	Title            string    `json:"title"`
	Content          string    `json:"content,omitempty"`
	WordCount        int       `json:"word_count"`
	Order            int       `json:"order"`
	Status           string    `json:"status"`
	DerivedStatus    string    `json:"derived_status"`
	DerivedRetryable bool      `json:"derived_retryable"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}

type ChapterDetailItem struct {
	ChapterItem
	DerivedTasks []DerivedTaskItem `json:"derived_tasks"`
}

type ChapterDerivedSnapshot struct {
	ChapterID        string            `json:"chapter_id"`
	DerivedStatus    string            `json:"derived_status"`
	DerivedRetryable bool              `json:"derived_retryable"`
	DerivedTasks     []DerivedTaskItem `json:"derived_tasks"`
	Error            string            `json:"error"`
}

type DerivedTaskItem struct {
	HandlerKey string `json:"handler_key"`
	Status     string `json:"status"`
	Attempts   int    `json:"attempts"`
	LastError  string `json:"last_error,omitempty"`
}

func derivedTaskItems(tasks []domain.DerivedTask) []DerivedTaskItem {
	items := make([]DerivedTaskItem, len(tasks))
	for index, task := range tasks {
		items[index] = DerivedTaskItem{
			HandlerKey: task.HandlerKey,
			Status:     string(task.Status),
			Attempts:   task.Attempts,
			LastError:  boundedDerivedAPIError(task.LastError),
		}
	}
	return items
}

func chapterItemFromRow(row *ent.Chapter, novelID string) ChapterItem {
	return ChapterItem{
		ID:               strconv.Itoa(row.ID),
		NovelID:          novelID,
		Title:            row.Title,
		Content:          row.Content,
		WordCount:        row.WordCount,
		Order:            row.Order,
		Status:           row.Status,
		DerivedStatus:    row.DerivedStatus,
		DerivedRetryable: chapterDerivedRetryable(row),
		CreatedAt:        row.CreatedAt,
		UpdatedAt:        row.UpdatedAt,
	}
}

// chapterListItemFromRow 构造不带正文的列表项。章节列表/小说详情的章节数组只用于目录展示与选择，
// 正文按需通过 GET /api/v1/chapters/{id} 加载，避免长篇小说的列表响应随总字数线性膨胀。
func chapterListItemFromRow(row *ent.Chapter, novelID string) ChapterItem {
	item := chapterItemFromRow(row, novelID)
	item.Content = ""
	return item
}

func chapterDerivedRetryable(row *ent.Chapter) bool {
	if row == nil || row.Status == string(domain.StatusStale) || strings.TrimSpace(row.DerivedGenerationID) == "" {
		return false
	}
	return row.DerivedStatus == string(domain.DerivedStatusFailed) || row.DerivedStatus == string(domain.DerivedStatusPending)
}

func boundedDerivedAPIError(value string) string {
	value = strings.TrimSpace(derivedSecretPattern.ReplaceAllString(value, "[internal identifier redacted]"))
	runes := []rune(value)
	if len(runes) > maxDerivedAPIErrorRunes {
		return string(runes[:maxDerivedAPIErrorRunes])
	}
	return value
}

func writeBoundedDerivedHTTPError(w http.ResponseWriter, err error, status int) {
	message := "derived task operation failed"
	if err != nil {
		message = boundedDerivedAPIError(err.Error())
	}
	http.Error(w, message, status)
}

func writeChapterDerivedSnapshot(w http.ResponseWriter, status int, snapshot ChapterDerivedSnapshot) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(snapshot)
}

type CreateNovelRequest struct {
	Title       string   `json:"title"`
	Description string   `json:"description,omitempty"`
	Type        string   `json:"type,omitempty"`
	Tags        []string `json:"tags,omitempty"`
}

type UpdateNovelRequest struct {
	Idea    *string `json:"idea,omitempty"`
	Outline *string `json:"outline,omitempty"`
}

type CreateChapterRequest struct {
	Title   string `json:"title,omitempty"`
	Content string `json:"content,omitempty"`
	Order   int    `json:"order,omitempty"`
	Status  string `json:"status,omitempty"`
}

type UpdateChapterRequest struct {
	Title   *string `json:"title,omitempty"`
	Content *string `json:"content,omitempty"`
	Order   *int    `json:"order,omitempty"`
	Status  *string `json:"status,omitempty"`
}

func (s *Server) corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := strings.TrimSpace(r.Header.Get("Origin"))
		if origin != "" {
			w.Header().Add("Vary", "Origin")
			if _, allowed := s.corsOrigins[origin]; allowed {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Accept")
			} else {
				http.Error(w, "origin not allowed", http.StatusForbidden)
				return
			}
		} else if strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "cross-site") {
			http.Error(w, "cross-site request not allowed", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) lifecycleMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancelCause(r.Context())
		stop := context.AfterFunc(s.lifecycleCtx, func() {
			cancel(context.Cause(s.lifecycleCtx))
		})
		defer func() {
			stop()
			cancel(context.Canceled)
		}()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *Server) HandleListNovels(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")

	if s.db == nil {
		http.Error(w, "database not configured", http.StatusInternalServerError)
		return
	}

	rows, err := s.db.Novel.
		Query().
		Order(ent.Desc(novel.FieldUpdatedAt), ent.Desc(novel.FieldCreatedAt)).
		All(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	items := make([]NovelSummary, 0, len(rows))
	for _, n := range rows {
		items = append(items, NovelSummary{
			ID:          fmt.Sprintf("%d", n.ID),
			Title:       n.Title,
			Description: n.Description,
			Status:      n.Status,
			Tags:        n.Tags,
			TotalTokens: n.TotalTokens,
			CreatedAt:   n.CreatedAt,
			UpdatedAt:   n.UpdatedAt,
		})
	}

	_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
}

func (s *Server) HandleOptions(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) HandleCreateNovel(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")

	if s.db == nil {
		http.Error(w, "database not configured", http.StatusInternalServerError)
		return
	}

	var req CreateNovelRequest
	if err := decodeStrictJSONObjectWithLimit(w, r, &req, []string{"title", "description", "type", "tags"}, 1<<20); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	title := strings.TrimSpace(req.Title)
	if title == "" {
		http.Error(w, "title is required", http.StatusBadRequest)
		return
	}

	description := strings.TrimSpace(req.Description)
	novelType := strings.TrimSpace(req.Type)
	tags := make([]string, 0, len(req.Tags)+1)
	if novelType != "" {
		tags = append(tags, novelType)
	}
	for _, t := range req.Tags {
		tt := strings.TrimSpace(t)
		if tt == "" {
			continue
		}
		if novelType != "" && tt == novelType {
			continue
		}
		tags = append(tags, tt)
	}

	row, err := s.db.Novel.
		Create().
		SetTitle(title).
		SetDescription(description).
		SetIdea("").
		SetOutline("").
		SetStatus("Draft").
		SetTags(tags).
		Save(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	item := NovelSummary{
		ID:          fmt.Sprintf("%d", row.ID),
		Title:       row.Title,
		Description: row.Description,
		Status:      row.Status,
		Tags:        row.Tags,
		CreatedAt:   row.CreatedAt,
		UpdatedAt:   row.UpdatedAt,
	}

	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"item": item})
}

func (s *Server) HandleGetNovel(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")

	if s.db == nil {
		http.Error(w, "database not configured", http.StatusInternalServerError)
		return
	}

	id, parseErr := parseIntParam(chi.URLParam(r, "id"))
	if parseErr != nil {
		http.Error(w, parseErr.Error(), http.StatusBadRequest)
		return
	}

	row, err := s.db.Novel.
		Query().
		Where(novel.ID(id)).
		WithChapters(func(q *ent.ChapterQuery) {
			q.Order(ent.Asc(chapter.FieldOrder), ent.Asc(chapter.FieldCreatedAt))
		}).
		Only(r.Context())
	if err != nil {
		if ent.IsNotFound(err) {
			http.Error(w, "novel not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	item := NovelDetail{
		ID:                    fmt.Sprintf("%d", row.ID),
		Title:                 row.Title,
		Description:           row.Description,
		Idea:                  row.Idea,
		Outline:               row.Outline,
		StylePrompt:           row.StylePrompt,
		TotalPromptTokens:     row.TotalPromptTokens,
		TotalCompletionTokens: row.TotalCompletionTokens,
		TotalTokens:           row.TotalTokens,
		Status:                row.Status,
		Tags:                  row.Tags,
		CreatedAt:             row.CreatedAt,
		UpdatedAt:             row.UpdatedAt,
	}

	chapters := make([]ChapterItem, 0, len(row.Edges.Chapters))
	for _, c := range row.Edges.Chapters {
		chapters = append(chapters, chapterListItemFromRow(c, item.ID))
	}

	_ = json.NewEncoder(w).Encode(map[string]any{
		"item":     item,
		"chapters": chapters,
	})
}

type DeleteNovelRequest struct {
	Confirm bool `json:"confirm"`
}

func (s *Server) HandleDeleteNovel(w http.ResponseWriter, r *http.Request) {
	if s.db == nil {
		http.Error(w, "database not configured", http.StatusInternalServerError)
		return
	}
	id, err := parseIntParam(chi.URLParam(r, "id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req DeleteNovelRequest
	if err := decodeStrictJSONObjectWithLimit(w, r, &req, []string{"confirm"}, 1<<20); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !req.Confirm {
		http.Error(w, "confirm must be true", http.StatusBadRequest)
		return
	}
	if !s.generationGuard.acquireMutation(id) {
		http.Error(w, "该小说正在生成或修改，不能删除", http.StatusConflict)
		return
	}
	defer s.generationGuard.releaseMutation(id)
	if err := deleteNovelWithIntegrity(r.Context(), s.db, id); err != nil {
		if ent.IsNotFound(err) {
			http.Error(w, "novel not found", http.StatusNotFound)
			return
		}
		http.Error(w, "novel deletion failed", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func deleteNovelWithIntegrity(ctx context.Context, client *ent.Client, novelID int) error {
	tx, err := client.Tx(ctx)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	txClient := tx.Client()
	if err := lockGenerationNovel(ctx, txClient, novelID); err != nil {
		return err
	}
	if _, err := txClient.Novel.Query().Where(novel.ID(novelID)).Only(ctx); err != nil {
		return err
	}
	chapterRows, err := txClient.Chapter.Query().Where(chapter.HasNovelWith(novel.ID(novelID))).All(ctx)
	if err != nil {
		return err
	}
	chapterIDs := make([]int, 0, len(chapterRows))
	for _, row := range chapterRows {
		chapterIDs = append(chapterIDs, row.ID)
	}
	if len(chapterIDs) > 0 {
		if _, err := txClient.CharacterStateVersion.Delete().Where(characterstateversion.ChapterIDIn(chapterIDs...)).Exec(ctx); err != nil {
			return err
		}
		if _, err := txClient.WorldStateVersion.Delete().Where(worldstateversion.ChapterIDIn(chapterIDs...)).Exec(ctx); err != nil {
			return err
		}
		if _, err := txClient.RelationshipStateVersion.Delete().Where(relationshipstateversion.ChapterIDIn(chapterIDs...)).Exec(ctx); err != nil {
			return err
		}
		if _, err := txClient.ChapterDerivedTask.Delete().Where(chapterderivedtask.ChapterIDIn(chapterIDs...)).Exec(ctx); err != nil {
			return err
		}
		if _, err := txClient.Chapter.Delete().Where(chapter.IDIn(chapterIDs...)).Exec(ctx); err != nil {
			return err
		}
	}
	novelKey := strconv.Itoa(novelID)
	if _, err := txClient.Relationship.Delete().Where(relationship.NovelID(novelKey)).Exec(ctx); err != nil {
		return err
	}
	if _, err := txClient.Character.Delete().Where(character.NovelID(novelKey)).Exec(ctx); err != nil {
		return err
	}
	if _, err := txClient.WorldSetting.Delete().Where(worldsetting.NovelID(novelKey)).Exec(ctx); err != nil {
		return err
	}
	if _, err := txClient.OutlinePhase.Delete().Where(outlinephase.HasNovelWith(novel.ID(novelID))).Exec(ctx); err != nil {
		return err
	}
	if _, err := txClient.MemoryEntry.Delete().Where(memoryentry.NovelID(novelKey)).Exec(ctx); err != nil {
		return err
	}
	if err := txClient.Novel.DeleteOneID(novelID).Exec(ctx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	return nil
}

func (s *Server) HandleListChapters(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")

	if s.db == nil {
		http.Error(w, "database not configured", http.StatusInternalServerError)
		return
	}

	novelID, err := parseIntParam(chi.URLParam(r, "id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	limit := 50
	offset := 0
	if v := strings.TrimSpace(r.URL.Query().Get("limit")); v != "" {
		if n, convErr := strconv.Atoi(v); convErr == nil && n > 0 && n <= 200 {
			limit = n
		}
	}
	if v := strings.TrimSpace(r.URL.Query().Get("offset")); v != "" {
		if n, convErr := strconv.Atoi(v); convErr == nil && n >= 0 {
			offset = n
		}
	}

	rows, err := s.db.Chapter.
		Query().
		Where(chapter.HasNovelWith(novel.ID(novelID))).
		Order(ent.Asc(chapter.FieldOrder), ent.Asc(chapter.FieldCreatedAt)).
		Limit(limit).
		Offset(offset).
		All(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	items := make([]ChapterItem, 0, len(rows))
	for _, c := range rows {
		items = append(items, chapterListItemFromRow(c, strconv.Itoa(novelID)))
	}

	_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
}

func (s *Server) HandleGetChapter(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")

	if s.db == nil {
		http.Error(w, "database not configured", http.StatusInternalServerError)
		return
	}

	id, err := parseIntParam(chi.URLParam(r, "id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	row, err := s.db.Chapter.
		Query().
		Where(chapter.ID(id)).
		WithNovel().
		Only(r.Context())
	if err != nil {
		if ent.IsNotFound(err) {
			http.Error(w, "chapter not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	novelID := ""
	if row.Edges.Novel != nil {
		novelID = strconv.Itoa(row.Edges.Novel.ID)
	}

	tasks := []domain.DerivedTask{}
	if generationID := strings.TrimSpace(row.DerivedGenerationID); generationID != "" && s.derivedTasks != nil {
		tasks, err = s.derivedTasks.List(r.Context(), row.ID, generationID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	item := ChapterDetailItem{
		ChapterItem:  chapterItemFromRow(row, novelID),
		DerivedTasks: derivedTaskItems(tasks),
	}

	_ = json.NewEncoder(w).Encode(map[string]any{"item": item})
}

func (s *Server) HandleCreateChapter(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")

	if s.db == nil {
		http.Error(w, "database not configured", http.StatusInternalServerError)
		return
	}

	novelID, err := parseIntParam(chi.URLParam(r, "id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if !s.generationGuard.acquireMutation(novelID) {
		http.Error(w, "该小说正在生成或修改，不能修改章节", http.StatusConflict)
		return
	}
	defer s.generationGuard.releaseMutation(novelID)

	var req CreateChapterRequest
	if err := decodeStrictJSONObjectWithLimit(w, r, &req, []string{"title", "content", "order", "status"}, 5<<20); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	order := req.Order
	title := strings.TrimSpace(req.Title)
	content := req.Content
	status := strings.TrimSpace(req.Status)
	if status == "" {
		status = "Draft"
	}

	row, err := createChapterWithIntegrity(
		r.Context(),
		s.db,
		novelID,
		order,
		title,
		content,
		status,
	)
	if err != nil {
		if ent.IsNotFound(err) {
			http.Error(w, "novel not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), chapterMutationHTTPStatus(err))
		return
	}
	item := chapterItemFromRow(row, strconv.Itoa(novelID))

	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"item": item})
}

func (s *Server) HandleUpdateChapter(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")

	if s.db == nil {
		http.Error(w, "database not configured", http.StatusInternalServerError)
		return
	}

	id, err := parseIntParam(chi.URLParam(r, "id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	chapterRow, queryErr := s.db.Chapter.Query().Where(chapter.ID(id)).WithNovel().Only(r.Context())
	if queryErr != nil {
		if ent.IsNotFound(queryErr) {
			http.Error(w, "chapter not found", http.StatusNotFound)
			return
		}
		http.Error(w, queryErr.Error(), http.StatusInternalServerError)
		return
	}
	chapterNovel, queryErr := chapterRow.Edges.NovelOrErr()
	if queryErr != nil {
		http.Error(w, queryErr.Error(), http.StatusInternalServerError)
		return
	}
	if !s.generationGuard.acquireMutation(chapterNovel.ID) {
		http.Error(w, "该小说正在生成或修改，不能修改章节", http.StatusConflict)
		return
	}
	defer s.generationGuard.releaseMutation(chapterNovel.ID)

	var req UpdateChapterRequest
	if err := decodeStrictJSONObjectWithLimit(w, r, &req, []string{"title", "content", "order", "status"}, 10<<20); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if req.Order != nil && *req.Order <= 0 {
		http.Error(w, "order must be > 0", http.StatusBadRequest)
		return
	}
	row, saveErr := updateChapterWithIntegrity(r.Context(), s.db, id, req)
	if saveErr != nil {
		if ent.IsNotFound(saveErr) {
			http.Error(w, "chapter not found", http.StatusNotFound)
			return
		}
		http.Error(w, saveErr.Error(), chapterMutationHTTPStatus(saveErr))
		return
	}

	novelID := ""
	n, queryErr := row.QueryNovel().Only(r.Context())
	if queryErr == nil && n != nil {
		novelID = fmt.Sprintf("%d", n.ID)
	}

	item := chapterItemFromRow(row, novelID)

	_ = json.NewEncoder(w).Encode(map[string]any{"item": item})
}

func (s *Server) HandleRetryChapterDerived(w http.ResponseWriter, r *http.Request) {
	if err := http.NewResponseController(w).SetWriteDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
		writeBoundedDerivedHTTPError(w, err, http.StatusInternalServerError)
		return
	}

	if s.db == nil || s.engine == nil {
		http.Error(w, "server not configured", http.StatusInternalServerError)
		return
	}
	chapterID, err := parseIntParam(chi.URLParam(r, "id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	row, err := s.db.Chapter.Query().Where(chapter.ID(chapterID)).WithNovel().Only(r.Context())
	if err != nil {
		if ent.IsNotFound(err) {
			http.Error(w, "chapter not found", http.StatusNotFound)
			return
		}
		writeBoundedDerivedHTTPError(w, err, http.StatusInternalServerError)
		return
	}
	novelRow, err := row.Edges.NovelOrErr()
	if err != nil {
		writeBoundedDerivedHTTPError(w, err, http.StatusInternalServerError)
		return
	}
	if !s.generationGuard.acquireMutation(novelRow.ID) {
		http.Error(w, "该小说正在生成或修改，不能重试派生处理", http.StatusConflict)
		return
	}
	defer s.generationGuard.releaseMutation(novelRow.ID)
	if !chapterDerivedRetryable(row) {
		http.Error(w, "chapter derived data is not retryable", http.StatusConflict)
		return
	}
	generationID := row.DerivedGenerationID
	if s.derivedTasks != nil {
		tasks, listErr := s.derivedTasks.List(r.Context(), row.ID, generationID)
		if listErr != nil {
			writeBoundedDerivedHTTPError(w, listErr, http.StatusInternalServerError)
			return
		}
		if len(tasks) != len(domain.DerivedHandlerKeys) {
			if err := s.derivedTasks.Initialize(r.Context(), row.ID, generationID, domain.DerivedTaskPending); err != nil {
				writeBoundedDerivedHTTPError(w, err, http.StatusInternalServerError)
				return
			}
		}
	}
	updated, err := s.db.Chapter.UpdateOneID(row.ID).Where(
		chapter.DerivedStatusIn(string(domain.DerivedStatusFailed), string(domain.DerivedStatusPending)),
		chapter.DerivedGenerationIDEQ(generationID),
	).SetDerivedStatus(string(domain.DerivedStatusPending)).Save(r.Context())
	if err != nil {
		writeBoundedDerivedHTTPError(w, err, chapterMutationHTTPStatus(err))
		return
	}
	state := &agents.GenerationState{
		GenerationID: generationID,
		NovelID:      strconv.Itoa(novelRow.ID),
		ChapterID:    strconv.Itoa(updated.ID),
		ChapterIndex: updated.Order,
		Draft:        updated.Content,
	}
	// 派生重试使用独立派生预算，不回落到正文生成超时。
	retryCtx, retryCancel := context.WithTimeout(s.lifecycleCtx, s.config.derivedTimeout())
	defer retryCancel()
	publishErr := s.engine.PublishChapterGenerated(retryCtx, state)
	statusCtx, statusCancel := context.WithTimeout(s.lifecycleCtx, 10*time.Second)
	defer statusCancel()
	latest := updated
	chapterLoaded := false
	var tasks []domain.DerivedTask
	settlementErr := publishErr
	if refreshed, refreshErr := s.db.Chapter.Get(statusCtx, updated.ID); refreshErr != nil {
		settlementErr = errors.Join(settlementErr, refreshErr)
	} else {
		latest = refreshed
		chapterLoaded = true
	}
	if chapterLoaded && latest.DerivedGenerationID != generationID {
		settlementErr = errors.Join(settlementErr, errGenerationChapterChanged)
	}
	if latest.DerivedGenerationID == generationID && s.derivedTasks != nil {
		if _, reconcileErr := s.derivedTasks.Reconcile(statusCtx, latest.ID, generationID); reconcileErr != nil {
			settlementErr = errors.Join(settlementErr, reconcileErr)
		} else if refreshed, refreshErr := s.db.Chapter.Get(statusCtx, latest.ID); refreshErr != nil {
			settlementErr = errors.Join(settlementErr, refreshErr)
		} else {
			latest = refreshed
		}
		listed, listErr := s.derivedTasks.List(statusCtx, latest.ID, generationID)
		if listErr != nil {
			settlementErr = errors.Join(settlementErr, listErr)
		} else {
			tasks = listed
		}
	}
	if len(tasks) == 0 && latest.DerivedGenerationID == generationID && latest.DerivedStatus == string(domain.DerivedStatusPending) {
		status := domain.DerivedStatusReady
		if publishErr != nil {
			status = domain.DerivedStatusFailed
		}
		if statusErr := setChapterDerivedStatus(statusCtx, s.db, latest.ID, generationID, status); statusErr != nil {
			settlementErr = errors.Join(settlementErr, statusErr)
		} else if refreshed, refreshErr := s.db.Chapter.Get(statusCtx, latest.ID); refreshErr != nil {
			settlementErr = errors.Join(settlementErr, refreshErr)
		} else {
			latest = refreshed
		}
	}
	if latest.DerivedStatus != string(domain.DerivedStatusReady) && settlementErr == nil {
		settlementErr = fmt.Errorf("derived tasks incomplete: %s", latest.DerivedStatus)
	}
	snapshotError := ""
	if settlementErr != nil {
		snapshotError = settlementErr.Error()
	}
	snapshot := ChapterDerivedSnapshot{
		ChapterID:        strconv.Itoa(latest.ID),
		DerivedStatus:    latest.DerivedStatus,
		DerivedRetryable: chapterDerivedRetryable(latest),
		DerivedTasks:     derivedTaskItems(tasks),
		Error:            boundedDerivedAPIError(snapshotError),
	}
	if settlementErr != nil {
		writeChapterDerivedSnapshot(w, http.StatusInternalServerError, snapshot)
		return
	}
	writeChapterDerivedSnapshot(w, http.StatusOK, snapshot)
}

func (s *Server) HandleDeleteChapter(w http.ResponseWriter, r *http.Request) {

	if s.db == nil {
		http.Error(w, "database not configured", http.StatusInternalServerError)
		return
	}

	id, err := parseIntParam(chi.URLParam(r, "id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	chapterRow, queryErr := s.db.Chapter.Query().Where(chapter.ID(id)).WithNovel().Only(r.Context())
	if queryErr != nil {
		if ent.IsNotFound(queryErr) {
			http.Error(w, "chapter not found", http.StatusNotFound)
			return
		}
		http.Error(w, queryErr.Error(), http.StatusInternalServerError)
		return
	}
	chapterNovel, queryErr := chapterRow.Edges.NovelOrErr()
	if queryErr != nil {
		http.Error(w, queryErr.Error(), http.StatusInternalServerError)
		return
	}
	if !s.generationGuard.acquireMutation(chapterNovel.ID) {
		http.Error(w, "该小说正在生成或修改，不能删除章节", http.StatusConflict)
		return
	}
	defer s.generationGuard.releaseMutation(chapterNovel.ID)

	deleteOpts := make([]deleteChapterOption, 0, 1)
	if resequence := strings.TrimSpace(r.URL.Query().Get("resequence")); resequence == "true" || resequence == "1" {
		deleteOpts = append(deleteOpts, WithChapterResequence())
	}
	if err := deleteChapterWithIntegrity(r.Context(), s.db, id, deleteOpts...); err != nil {
		if ent.IsNotFound(err) {
			http.Error(w, "chapter not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), chapterMutationHTTPStatus(err))
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) HTTPServer() *http.Server {
	return &http.Server{
		Addr:              s.config.ListenAddr,
		Handler:           s.router,
		ReadHeaderTimeout: s.config.ReadHeaderTimeout,
		ReadTimeout:       s.config.ReadTimeout,
		WriteTimeout:      s.config.WriteTimeout,
		IdleTimeout:       s.config.IdleTimeout,
		MaxHeaderBytes:    1 << 20,
	}
}

func (s *Server) Shutdown(ctx context.Context, httpServer *http.Server) error {
	s.cancelLifecycle()
	shutdownErr := httpServer.Shutdown(ctx)
	capacityErr := s.modelCapacity.closeAndWait(ctx)
	if shutdownErr != nil {
		return shutdownErr
	}
	return capacityErr
}

func parseIntParam(v string) (int, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, fmt.Errorf("empty id")
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid id: %q", v)
	}
	return n, nil
}

func wordCountOf(s string) int {
	return len([]rune(strings.TrimSpace(s)))
}

func chapterTitle(index int) string {
	if index <= 0 {
		return "未命名章节"
	}
	return fmt.Sprintf("第%d章", index)
}

// chapterNumberPrefixPattern 匹配标题开头的“第N章”（阿拉伯或中文数字），用于避免重复补章节序号。
var chapterNumberPrefixPattern = regexp.MustCompile(`^第\s*[0-9０-９零〇一二三四五六七八九十百两]+\s*章`)

// formatChapterTitle 把章节标题格式化为“第N章 · 标题”，与前端 formatChapterTitle 保持一致：
// 默认标题（空或“第N章”）显示为“第N章”；自定义/模型标题前补章节序号，除非标题已含“第N章”。
func formatChapterTitle(order int, title string) string {
	defaultTitle := chapterTitle(order)
	trimmed := strings.TrimSpace(title)
	if trimmed == "" || trimmed == defaultTitle {
		return defaultTitle
	}
	if chapterNumberPrefixPattern.MatchString(trimmed) {
		return trimmed
	}
	return defaultTitle + " · " + trimmed
}

type CancelGenerationRequest struct {
	GenerationID string `json:"generation_id"`
}

var errRequestBodyTooLarge = errors.New("request body too large")

func decodeStrictJSONObjectWithLimit(w http.ResponseWriter, r *http.Request, dst any, fields []string, maxBytes int64) error {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBytes))
	var raw json.RawMessage
	if err := decoder.Decode(&raw); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return errRequestBodyTooLarge
		}
		return fmt.Errorf("invalid json: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return errRequestBodyTooLarge
		}
		if err == nil {
			return errors.New("request body must contain one JSON object")
		}
		return fmt.Errorf("invalid trailing json: %w", err)
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil || object == nil {
		return errors.New("request body must be a JSON object")
	}
	for _, field := range fields {
		if value, ok := object[field]; ok && string(bytes.TrimSpace(value)) == "null" {
			return fmt.Errorf("%s must not be null", field)
		}
	}
	strict := json.NewDecoder(bytes.NewReader(raw))
	strict.DisallowUnknownFields()
	if err := strict.Decode(dst); err != nil {
		return fmt.Errorf("invalid json: %w", err)
	}
	return nil
}

func decodeStrictJSONObject(w http.ResponseWriter, r *http.Request, dst any, fields []string) error {
	return decodeStrictJSONObjectWithLimit(w, r, dst, fields, 1<<20)
}

type GenerateChapterRequest struct {
	NovelID           *int   `json:"novel_id"`
	ChapterID         *int   `json:"chapter_id,omitempty"`
	Persist           *bool  `json:"persist,omitempty"`
	ChapterIndex      *int   `json:"chapter_index,omitempty"`
	EventChapterCount *int   `json:"event_chapter_count,omitempty"`
	Outline           string `json:"outline,omitempty"`
	Idea              string `json:"idea,omitempty"`
	ExistingOutline   string `json:"existing_outline,omitempty"`
	OutlineMode       string `json:"outline_mode,omitempty"`
	OutlineStart      *int   `json:"outline_start,omitempty"`
	OutlineEnd        *int   `json:"outline_end,omitempty"`
	EditorNotes       string `json:"editor_notes,omitempty"`
	ManualContext     string `json:"manual_context,omitempty"`
}

func decodeGenerateChapterRequest(w http.ResponseWriter, r *http.Request) (GenerateChapterRequest, error) {
	var req GenerateChapterRequest
	err := decodeStrictJSONObject(w, r, &req, []string{"novel_id", "chapter_id", "persist", "chapter_index", "event_chapter_count", "outline", "idea", "existing_outline", "outline_mode", "outline_start", "outline_end", "editor_notes", "manual_context"})
	return req, err
}

func normalizeGenerateChapterRequest(req GenerateChapterRequest) (GenerateChapterRequest, error) {
	if req.NovelID == nil || *req.NovelID <= 0 {
		return req, errors.New("novel_id must be a positive integer")
	}
	if req.ChapterID != nil && *req.ChapterID <= 0 {
		return req, errors.New("chapter_id must be a positive integer")
	}
	if req.ChapterIndex != nil && *req.ChapterIndex <= 0 {
		return req, errors.New("chapter_index must be a positive integer")
	}
	if req.EventChapterCount != nil && (*req.EventChapterCount < 2 || *req.EventChapterCount > 3) {
		return req, errors.New("event_chapter_count must be 2 or 3")
	}
	if req.OutlineMode != "" && req.OutlineMode != "full" && req.OutlineMode != "extend" {
		return req, errors.New("outline_mode must be full or extend")
	}
	if (req.OutlineStart == nil) != (req.OutlineEnd == nil) {
		return req, errors.New("outline_start and outline_end must be provided together")
	}
	if req.OutlineStart != nil && (*req.OutlineStart <= 0 || *req.OutlineEnd <= 0 || *req.OutlineStart > *req.OutlineEnd) {
		return req, errors.New("outline range is invalid")
	}
	if req.ChapterIndex == nil {
		value := 1
		req.ChapterIndex = &value
	}
	if req.Persist == nil {
		value := true
		req.Persist = &value
	}
	req.Outline = strings.TrimSpace(req.Outline)
	req.Idea = strings.TrimSpace(req.Idea)
	req.ExistingOutline = strings.TrimSpace(req.ExistingOutline)
	req.OutlineMode = strings.TrimSpace(req.OutlineMode)
	req.EditorNotes = strings.TrimSpace(req.EditorNotes)
	req.ManualContext = strings.TrimSpace(req.ManualContext)
	return req, nil
}

type generationStatus string

const (
	generationStatusSuccess   generationStatus = "success"
	generationStatusError     generationStatus = "error"
	generationStatusCancelled generationStatus = "cancelled"
)

type generationResult struct {
	GenerationID string           `json:"generation_id"`
	Status       generationStatus `json:"status"`
	Message      string           `json:"message,omitempty"`
	ErrorCode    string           `json:"error_code,omitempty"`
	ChapterID    string           `json:"chapter_id,omitempty"`
	ChapterIDs   []string         `json:"chapter_ids,omitempty"`
	Persisted    bool             `json:"persisted,omitempty"`
	// ReviewWarning 在审查重试耗尽但仍保存正文时携带面向用户的提示（非空表示“已保存但未通过最终审查”）。
	ReviewWarning string `json:"review_warning,omitempty"`
	// Text 仅用于局部改写接口：终态携带完整替换文本，便于客户端在流中断时也能兜底。
	Text  string                  `json:"text,omitempty"`
	Usage *modeldomain.TokenUsage `json:"usage,omitempty"`
}

func (s *Server) HandleCancelGeneration(
	w http.ResponseWriter,
	r *http.Request,
) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")

	novelID, err := parseIntParam(chi.URLParam(r, "id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	var req CancelGenerationRequest
	if err := decodeStrictJSONObjectWithLimit(w, r, &req, []string{"generation_id"}, 1<<20); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	req.GenerationID = strings.TrimSpace(req.GenerationID)
	if req.GenerationID == "" {
		http.Error(w, "generation_id is required", http.StatusBadRequest)
		return
	}

	switch s.generationGuard.cancel(
		novelID,
		req.GenerationID,
		errGenerationCancelled,
	) {
	case generationCancelAccepted:
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"generation_id": req.GenerationID,
			"status":        "cancelling",
		})
	case generationCancelNotFound:
		http.Error(w, "no active generation for novel", http.StatusNotFound)
	case generationCancelConflict:
		http.Error(w, "generation_id does not match active generation", http.StatusConflict)
	}
}

func (s *Server) HandleGenerateChapter(w http.ResponseWriter, r *http.Request) {
	request, err := decodeGenerateChapterRequest(w, r)
	if err != nil {
		if errors.Is(err, errRequestBodyTooLarge) {
			http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, err.Error(), http.StatusBadRequest)
		}
		return
	}
	request, err = normalizeGenerateChapterRequest(request)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if request.EventChapterCount != nil {
		s.HandleGenerateEvent(w, r, request)
		return
	}
	if s.engine == nil {
		http.Error(w, "engine not configured", http.StatusInternalServerError)
		return
	}
	novelIDInt := *request.NovelID
	novelID := strconv.Itoa(novelIDInt)
	chapterIndex := *request.ChapterIndex
	persist := *request.Persist
	chapterIDStr := ""
	if request.ChapterID != nil {
		chapterIDStr = strconv.Itoa(*request.ChapterID)
	}
	outline := request.Outline
	idea := request.Idea
	editorNotes := request.EditorNotes
	manualContext := request.ManualContext
	existingOutline := request.ExistingOutline
	outlineStart, outlineEnd := 0, 0
	if request.OutlineStart != nil {
		outlineStart, outlineEnd = *request.OutlineStart, *request.OutlineEnd
	}
	session := s.admitGeneration(w, r, novelIDInt, generationSessionOptions{startMessage: "生成已开始"})
	if session == nil {
		return
	}
	defer session.close()
	generationID := session.generationID
	ctx := session.ctx
	usageRecorder := session.usage
	sse := session.sse
	cancelGeneration := session.cancelGeneration

	finishSync := func(runErr error, finalState *agents.GenerationState) {
		cause := s.generationGuard.finish(novelIDInt, generationID)
		result := classifyGenerationResult(
			generationID,
			cause,
			runErr,
			finalState,
		)
		result.Usage = usageSnapshot(usageRecorder)
		s.recordNovelUsage(s.lifecycleCtx, novelIDInt, result.Usage)
		s.recordGenerationHistory(s.lifecycleCtx, novelIDInt, "chapter", result)
		session.release()
		if r.Context().Err() == nil {
			if terminalErr := sse.terminal(result); terminalErr != nil {
				logGenerationDiagnostic(generationID, "terminal_delivery", "error", "terminal_delivery_failed", nil)
			} else if result.Status == generationStatusSuccess {
				logGenerationDiagnostic(generationID, "terminal_delivery", "success", "", nil)
			}
		}
	}

	var initialNovelUpdatedAt time.Time
	if s.db != nil {
		loadCtx, loadCancel := context.WithTimeout(r.Context(), 5*time.Second)
		row, qErr := s.db.Novel.Query().Where(novel.ID(novelIDInt)).Only(loadCtx)
		loadCancel()
		if qErr != nil {
			if ent.IsNotFound(qErr) {
				finishSync(errGenerationNovelNotFound, nil)
				return
			}
			finishSync(fmt.Errorf("load novel for generation: %w", qErr), nil)
			return
		}
		initialNovelUpdatedAt = row.UpdatedAt
		if idea == "" {
			idea = strings.TrimSpace(row.Idea)
		}
		if outline == "" {
			outline = strings.TrimSpace(row.Outline)
		}
		if existingOutline == "" {
			existingOutline = strings.TrimSpace(row.Outline)
		}
		editorNotes = mergeNovelStylePrompt(row.StylePrompt, editorNotes)
	} else {
		// 无数据库（仅测试或未配置）：仍尝试合并请求里显式提供的文风设定。
		editorNotes = mergeNovelStylePrompt("", editorNotes)
	}

	if outline == "" && idea == "" && existingOutline == "" {
		finishSync(errGenerationMissingSource, nil)
		return
	}

	var chapterTarget *generationChapterTarget
	if persist {
		if s.chapterStore == nil {
			finishSync(errors.New("database not configured"), nil)
			return
		}
		chapterIDInt := 0
		if strings.TrimSpace(chapterIDStr) != "" {
			chapterIDInt, err = parseIntParam(chapterIDStr)
			if err != nil {
				finishSync(err, nil)
				return
			}
		}
		prepareCtx, prepareCancel := context.WithTimeout(ctx, 10*time.Second)
		chapterTarget, err = s.chapterStore.Prepare(
			prepareCtx,
			novelIDInt,
			chapterIDInt,
			chapterIndex,
		)
		prepareCancel()
		if err != nil {
			finishSync(err, nil)
			return
		}
		if !initialNovelUpdatedAt.IsZero() &&
			!chapterTarget.NovelUpdatedAt.Equal(initialNovelUpdatedAt) {
			finishSync(errGenerationChapterChanged, nil)
			return
		}
	}

	streamChan := make(chan agents.GenerationStreamEvent)
	streamSink := func(streamCtx context.Context, event agents.GenerationStreamEvent) error {
		if event.Type != agents.GenerationStreamEventToken &&
			event.Type != agents.GenerationStreamEventRetry &&
			event.Type != agents.GenerationStreamEventStage {
			cancelGeneration(errGenerationProtocol)
			return errGenerationProtocol
		}
		select {
		case streamChan <- event:
			return nil
		case <-streamCtx.Done():
			return streamCtx.Err()
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	chapterID := ""
	chapterIndexForGeneration := chapterIndex
	if chapterTarget != nil {
		if chapterTarget.ID > 0 {
			chapterID = strconv.Itoa(chapterTarget.ID)
		}
		chapterIndexForGeneration = chapterTarget.Order
	}
	state := &agents.GenerationState{
		GenerationID:    generationID,
		NovelID:         novelID,
		ChapterID:       chapterID,
		ChapterIndex:    chapterIndexForGeneration,
		Idea:            idea,
		FullOutline:     outline,
		EditorNotes:     editorNotes,
		ManualContext:   manualContext,
		ExistingOutline: existingOutline,
		OutlineStart:    outlineStart,
		OutlineEnd:      outlineEnd,
		PreviousContinuity: func() agents.ContinuityPacket {
			if chapterTarget == nil {
				return agents.ContinuityPacket{}
			}
			return chapterTarget.PreviousContinuity
		}(),
		PreviousChapterTail: func() string {
			if chapterTarget == nil {
				return ""
			}
			return chapterTarget.PreviousChapterTail
		}(),
		RecentChapterTexts: func() []string {
			if chapterTarget == nil {
				return nil
			}
			return append([]string(nil), chapterTarget.RecentChapterTexts...)
		}(),
	}

	logGenerationDiagnostic(generationID, "context_preparation", "started", "", nil)
	prepared, prepErr := s.engine.PrepareContext(ctx, state)
	if prepErr != nil {
		contextErr := &contextPreparationError{cause: prepErr}
		code, _ := publicGenerationError(contextErr)
		logGenerationDiagnostic(
			generationID,
			"context_preparation",
			"error",
			code,
			contextErr,
		)
		finishSync(contextErr, nil)
		return
	}
	if prepared == nil {
		logGenerationDiagnostic(
			generationID,
			"context_preparation",
			"error",
			"context_preparation_failed",
			&contextPreparationError{cause: errors.New("no state returned")},
		)
		finishSync(&contextPreparationError{cause: errors.New("no state returned")}, nil)
		return
	}
	prepared.GenerationID = generationID
	prepared.StreamSink = streamSink
	prepared.NovelID = novelID

	meta := map[string]interface{}{
		"chapter_index": prepared.ChapterIndex,
		"chapter_id": func() any {
			if chapterID == "" {
				return nil
			}
			return chapterID
		}(),
		"context_stats": map[string]int{
			"context_lines":    1 + strings.Count(prepared.Context, "\n"),
			"scene_card_lines": 1 + strings.Count(prepared.SceneCard, "\n"),
		},
	}
	if err := sse.send("context_meta", meta); err != nil {
		cancelGeneration(err)
		return
	}
	// 上下文正文通过独立事件发送，保持 context_meta 只含安全摘要的既有契约。
	if err := sse.send("context_detail", generationContextDetail(prepared)); err != nil {
		cancelGeneration(err)
		return
	}

	resultChan := make(chan generationResult, 1)
	// 后台 goroutine 接管 lease/capacity 的生命周期；defer session.close() 只负责上下文清理。
	session.detach()
	go func() {
		finalState, runErr := s.engine.RunChapterGeneration(ctx, prepared)
		failedStage := "chapter_generation"
		canSaveQualityExhausted := finalState != nil && finalState.SaveEligible && errors.Is(runErr, workflows.ErrReviewRetryLimit)
		splitCount := 0
		if (runErr == nil || canSaveQualityExhausted) && persist && finalState != nil {
			splitCount = agents.LongDraftChapterCount(finalState.Draft)
		}
		if (runErr == nil || canSaveQualityExhausted) && persist && finalState != nil {
			if chapterTarget.ID > 0 {
				finalState.ChapterID = strconv.Itoa(chapterTarget.ID)
			}
			finalState.NovelID = novelID
			finalState.GenerationID = generationID
			// 超长草稿将由保存阶段按自然边界拆成多章，各章单独派生连续性；跳过对整篇做模型连续性提取。
			if splitCount == 0 {
				failedStage = "continuity_extraction"
				finalState, runErr = s.engine.ExtractContinuity(ctx, finalState)
				if finalState != nil {
					finalState.GenerationID = generationID
				}
			}
			if runErr == nil && canSaveQualityExhausted {
				runErr = nil
			}
		}
		cause := s.generationGuard.finish(novelIDInt, generationID)
		result := classifyGenerationResult(generationID, cause, runErr, finalState)
		if result.Status == generationStatusError {
			logGenerationDiagnostic(generationID, failedStage, "error", result.ErrorCode, runErr)
		} else if result.Status == generationStatusCancelled {
			logGenerationDiagnostic(generationID, failedStage, "cancelled", result.ErrorCode, runErr)
		} else if finalState != nil && finalState.ReviewDegraded {
			// 审查结构化协议失败被软通过：正文未真正经过质量审查，记录一条降级诊断便于排查。
			logReviewDegraded(generationID, finalState.ReviewDegradedReason)
		}

		if result.Status == generationStatusSuccess && persist {
			// 后处理使用独立预算：从章节落库完成后再计时，不与正文生成共享 generationDeadline。
			postprocessCtx, cancelPostprocess := context.WithTimeout(
				s.lifecycleCtx,
				s.config.derivedTimeout(),
			)
			defer cancelPostprocess()
			saveCtx, saveCancel := context.WithTimeout(postprocessCtx, 10*time.Second)
			var chapterIDs []int
			var splitSegments []string
			var saveErr error
			if splitCount >= 2 {
				chapterIDs, splitSegments, saveErr = saveSplitChapters(saveCtx, s.chapterStore, chapterTarget, finalState, generationID, splitCount)
			} else {
				var singleID int
				singleID, saveErr = s.chapterStore.Save(saveCtx, chapterTarget, finalState)
				if saveErr == nil {
					chapterIDs = []int{singleID}
				}
			}
			saveCancel()
			if saveErr != nil {
				code, message := publicGenerationError(saveErr)
				logGenerationDiagnostic(generationID, "persistence", "error", code, saveErr)
				result = generationResult{GenerationID: generationID, Status: generationStatusError, Message: message, ErrorCode: code}
			} else {
				ids := make([]string, len(chapterIDs))
				for index, chapterID := range chapterIDs {
					ids[index] = strconv.Itoa(chapterID)
				}
				finalState.ChapterID = ids[0]
				result.ChapterID = ids[0]
				result.Persisted = true
				if len(ids) > 1 {
					result.ChapterIDs = ids
					result.Message = fmt.Sprintf("因篇幅较长已自动拆为 %d 章", len(ids))
				}
				// 审查重试耗尽但仍保存：保留面向用户的问题提示，不覆盖已有的拆章说明，而是拼接在后面。
				// classifyGenerationResult 在单章成功时已把 Message 设为 ReviewWarning，此时不重复拼接。
				if result.ReviewWarning != "" && result.Message != result.ReviewWarning {
					if result.Message != "" {
						result.Message += "；" + result.ReviewWarning
					} else {
						result.Message = result.ReviewWarning
					}
				}
				for index, chapterID := range chapterIDs {
					chapterState := finalState
					if len(chapterIDs) > 1 {
						// 拆章后每章各自派生：必须带上该章自己的序号与分段正文，
						// 否则角色/世界观派生会因 ChapterIndex=0 校验失败，记忆也会错误地按整篇生成。
						chapterState = splitDerivedChapterState(
							novelID,
							generationID,
							chapterID,
							chapterTarget.Order+index,
							splitSegments[index],
						)
					}
					publishErr := s.engine.PublishChapterGenerated(postprocessCtx, chapterState)
					statusCtx, statusCancel := context.WithTimeout(s.lifecycleCtx, 10*time.Second)
					derivedErr := s.finalizeDerivedAfterPublish(
						statusCtx,
						chapterID,
						generationID,
						publishErr,
					)
					statusCancel()
					if derivedErr != nil {
						logGenerationDiagnostic(generationID, "derived_processing", "error", "derived_processing_failed", derivedErr)
					}
				}
			}
		}

		s.releaseGenerationAdmission(novelIDInt, generationID)
		result.Usage = usageSnapshot(usageRecorder)
		s.recordNovelUsage(s.lifecycleCtx, novelIDInt, result.Usage)
		s.recordGenerationHistory(s.lifecycleCtx, novelIDInt, "chapter", result)
		resultChan <- result
	}()

	streamEvents := (<-chan agents.GenerationStreamEvent)(streamChan)
	protocolFailed := false
	for {
		select {
		case <-r.Context().Done():
			return
		case result := <-resultChan:
			if r.Context().Err() != nil {
				return
			}
			if protocolFailed {
				result = generationResult{GenerationID: generationID, Status: generationStatusError, Message: "生成连接协议异常", ErrorCode: "generation_protocol_error", Usage: result.Usage}
			}
			if terminalErr := sse.terminal(result); terminalErr != nil {
				logGenerationDiagnostic(generationID, "terminal_delivery", "error", "terminal_delivery_failed", nil)
				cancelGeneration(terminalErr)
			} else if result.Status == generationStatusSuccess {
				logGenerationDiagnostic(generationID, "terminal_delivery", "success", "", nil)
			}
			return
		case streamEvent := <-streamEvents:
			var sendErr error
			switch streamEvent.Type {
			case agents.GenerationStreamEventRetry:
				sendErr = sse.send("retry", map[string]interface{}{
					"retry_count": streamEvent.RetryCount,
					"critique":    streamEvent.Critique,
				})
			case agents.GenerationStreamEventToken:
				sendErr = sse.send("token", map[string]string{
					"token": streamEvent.Token,
				})
			case agents.GenerationStreamEventStage:
				sendErr = sse.send("stage", map[string]string{
					"stage": streamEvent.Stage,
				})
			default:
				protocolFailed = true
				streamEvents = nil
				cancelGeneration(errGenerationProtocol)
				continue
			}
			if sendErr != nil {
				cancelGeneration(sendErr)
				return
			}
		}
	}
}

// generationContextDetail 组装本次生成实际使用的上下文正文，
// 通过独立的 context_detail 事件发送给前端展示（只读）。
func generationContextDetail(prepared *agents.GenerationState) map[string]any {
	if prepared == nil {
		return map[string]any{}
	}
	return map[string]any{
		"chapter_index":  prepared.ChapterIndex,
		"full_outline":   prepared.FullOutline,
		"outline":        prepared.Outline,
		"scene_card":     prepared.SceneCard,
		"context":        prepared.Context,
		"editor_notes":   prepared.EditorNotes,
		"manual_context": prepared.ManualContext,
	}
}

func truncate(s string, max int) string {
	s = strings.TrimSpace(s)
	if max <= 0 || s == "" {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max]) + "..."
}

type PreviewContextRequest struct {
	NovelID         *int   `json:"novel_id"`
	ChapterIndex    *int   `json:"chapter_index,omitempty"`
	Outline         string `json:"outline,omitempty"`
	Idea            string `json:"idea,omitempty"`
	ExistingOutline string `json:"existing_outline,omitempty"`
	OutlineMode     string `json:"outline_mode,omitempty"`
	OutlineStart    *int   `json:"outline_start,omitempty"`
	OutlineEnd      *int   `json:"outline_end,omitempty"`
	EditorNotes     string `json:"editor_notes,omitempty"`
	ManualContext   string `json:"manual_context,omitempty"`
}

func decodePreviewContextRequest(w http.ResponseWriter, r *http.Request) (PreviewContextRequest, error) {
	var req PreviewContextRequest
	if err := decodeStrictJSONObject(w, r, &req, []string{"novel_id", "chapter_index", "outline", "idea", "existing_outline", "outline_mode", "outline_start", "outline_end", "editor_notes", "manual_context"}); err != nil {
		return req, err
	}
	if req.NovelID == nil || *req.NovelID <= 0 {
		return req, errors.New("novel_id must be a positive integer")
	}
	if req.ChapterIndex != nil && *req.ChapterIndex <= 0 {
		return req, errors.New("chapter_index must be a positive integer")
	}
	if req.OutlineMode != "" && req.OutlineMode != "full" && req.OutlineMode != "extend" && req.OutlineMode != "replan_unfinished" {
		return req, errors.New("outline_mode is invalid")
	}
	if (req.OutlineStart == nil) != (req.OutlineEnd == nil) {
		return req, errors.New("outline_start and outline_end must be provided together")
	}
	if req.OutlineStart != nil && (*req.OutlineStart <= 0 || *req.OutlineEnd <= 0 || *req.OutlineStart > *req.OutlineEnd) {
		return req, errors.New("outline range is invalid")
	}
	if req.ChapterIndex == nil {
		value := 1
		req.ChapterIndex = &value
	}
	req.Outline = strings.TrimSpace(req.Outline)
	req.Idea = strings.TrimSpace(req.Idea)
	req.ExistingOutline = strings.TrimSpace(req.ExistingOutline)
	req.OutlineMode = strings.TrimSpace(req.OutlineMode)
	req.EditorNotes = strings.TrimSpace(req.EditorNotes)
	req.ManualContext = strings.TrimSpace(req.ManualContext)
	return req, nil
}

const previewOutlineTimeout = 5 * time.Minute

type previewContextErrorPayload struct {
	ErrorCode string `json:"error_code"`
	Message   string `json:"message"`
}

func classifyPreviewContextError(err error) (int, previewContextErrorPayload) {
	if errors.Is(err, context.DeadlineExceeded) {
		return http.StatusGatewayTimeout, previewContextErrorPayload{ErrorCode: "generation_timeout", Message: "大纲生成超时，请稍后重试"}
	}
	if errors.Is(err, context.Canceled) {
		return http.StatusRequestTimeout, previewContextErrorPayload{ErrorCode: "generation_cancelled", Message: "大纲生成已取消"}
	}
	var providerErr *llminfra.ProviderError
	if errors.As(err, &providerErr) {
		if providerErr.Retryable {
			return http.StatusTooManyRequests, previewContextErrorPayload{ErrorCode: "provider_busy", Message: "模型服务繁忙，请稍后重试"}
		}
		return http.StatusBadGateway, previewContextErrorPayload{ErrorCode: "provider_error", Message: "模型服务请求失败，请检查配置后重试"}
	}
	var diagnosticCoder safeGenerationDiagnosticCoder
	if errors.As(err, &diagnosticCoder) {
		code := diagnosticCoder.SafeDiagnosticCode()
		if code != "structured_response_invalid" && generationDiagnosticIssueCodes[code] {
			return http.StatusUnprocessableEntity, previewContextErrorPayload{ErrorCode: "outline_validation_failed", Message: "大纲内容无法通过校验，请重试"}
		}
		if code == "structured_response_invalid" {
			return http.StatusBadGateway, previewContextErrorPayload{ErrorCode: "structured_response_invalid", Message: "模型返回格式异常，请重试"}
		}
	}
	var stageErr *workflows.WorkflowStageError
	if errors.As(err, &stageErr) {
		return http.StatusBadGateway, previewContextErrorPayload{ErrorCode: "context_preparation_failed", Message: "大纲上下文准备失败，请重试"}
	}
	return http.StatusInternalServerError, previewContextErrorPayload{ErrorCode: "context_preparation_failed", Message: "大纲上下文准备失败，请重试"}
}

func writePreviewContextError(w http.ResponseWriter, status int, response previewContextErrorPayload) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(response)
}

func (s *Server) HandlePreviewContext(w http.ResponseWriter, r *http.Request) {
	req, err := decodePreviewContextRequest(w, r)
	if err != nil {
		if errors.Is(err, errRequestBodyTooLarge) {
			http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, err.Error(), http.StatusBadRequest)
		}
		return
	}
	if s.engine == nil {
		http.Error(w, "engine not configured", http.StatusInternalServerError)
		return
	}
	novelID := strconv.Itoa(*req.NovelID)
	chapterIndex := *req.ChapterIndex
	outline := req.Outline
	idea := req.Idea
	editorNotes := req.EditorNotes
	manualContext := req.ManualContext
	existingOutline := req.ExistingOutline
	outlineStart, outlineEnd := 0, 0
	if req.OutlineStart != nil {
		outlineStart, outlineEnd = *req.OutlineStart, *req.OutlineEnd
	}
	timeout := s.config.GenerationTimeout
	if req.OutlineMode == "full" || req.OutlineMode == "extend" {
		if timeout <= 0 || timeout > previewOutlineTimeout {
			timeout = previewOutlineTimeout
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	if s.db != nil {
		// 总是加载小说行：除了补齐缺失的 Idea/大纲，还需要读取小说级文风设定拼进作者指令。
		loadCtx, loadCancel := context.WithTimeout(ctx, 5*time.Second)
		row, qErr := s.db.Novel.Query().Where(novel.ID(*req.NovelID)).Only(loadCtx)
		loadCancel()
		if qErr != nil {
			if ent.IsNotFound(qErr) {
				http.Error(w, "novel not found", http.StatusNotFound)
				return
			}
			if errors.Is(qErr, context.DeadlineExceeded) {
				writePreviewContextError(w, http.StatusGatewayTimeout, previewContextErrorPayload{ErrorCode: "generation_timeout", Message: "加载小说超时，请稍后重试"})
				return
			}
			http.Error(w, "failed to load novel", http.StatusInternalServerError)
			return
		}
		if idea == "" {
			idea = strings.TrimSpace(row.Idea)
		}
		if outline == "" && req.OutlineMode != "full" {
			outline = strings.TrimSpace(row.Outline)
		}
		if existingOutline == "" && req.OutlineMode != "full" {
			existingOutline = strings.TrimSpace(row.Outline)
		}
		editorNotes = mergeNovelStylePrompt(row.StylePrompt, editorNotes)
	}
	if req.OutlineMode == "replan_unfinished" && outline == "" && existingOutline == "" {
		http.Error(w, "replan_unfinished requires an existing outline", http.StatusBadRequest)
		return
	}
	if req.OutlineMode != "replan_unfinished" && outline == "" && idea == "" && existingOutline == "" {
		http.Error(w, "Missing outline and idea (no saved outline found)", http.StatusBadRequest)
		return
	}
	if !s.modelCapacity.tryAcquire() {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "模型正在处理其他任务，请稍后再试", http.StatusTooManyRequests)
		return
	}
	defer s.modelCapacity.release()
	previousContinuity := agents.ContinuityPacket{}
	previousChapterTail := ""
	var preservedPhases []*ent.OutlinePhase
	if s.db != nil && chapterIndex > 1 {
		loadCtx, loadCancel := context.WithTimeout(ctx, 5*time.Second)
		previous, qErr := s.db.Chapter.Query().Where(
			chapter.OrderEQ(chapterIndex-1),
			chapter.HasNovelWith(novel.ID(*req.NovelID)),
		).Only(loadCtx)
		loadCancel()
		if qErr == nil {
			previousContinuity = continuityPacketFromChapter(previous)
			previousChapterTail = lastRunes(previous.Content, maxPreviousChapterTailRunes)
		} else if !ent.IsNotFound(qErr) {
			if errors.Is(qErr, context.DeadlineExceeded) {
				writePreviewContextError(w, http.StatusGatewayTimeout, previewContextErrorPayload{ErrorCode: "generation_timeout", Message: "加载上一章接力超时，请稍后重试"})
				return
			}
			http.Error(w, "failed to load previous chapter", http.StatusInternalServerError)
			return
		}
	}
	state := &agents.GenerationState{NovelID: novelID, ChapterIndex: chapterIndex, FullOutline: outline, Idea: idea, EditorNotes: editorNotes, ManualContext: manualContext, ExistingOutline: existingOutline, OutlineStart: outlineStart, OutlineEnd: outlineEnd, OutlineMode: req.OutlineMode, PreviousContinuity: previousContinuity, PreviousChapterTail: previousChapterTail}
	if req.OutlineMode == "replan_unfinished" && s.db != nil {
		preservedPhases, phaseErr := s.db.OutlinePhase.Query().Where(
			outlinephase.HasNovelWith(novel.ID(*req.NovelID)),
			outlinephase.StatusEQ("frozen"),
		).Order(outlinephase.ByOrdinal()).All(ctx)
		if phaseErr != nil {
			http.Error(w, "failed to load protected outline phases", http.StatusInternalServerError)
			return
		}
		state.ReplanPreservedOutline = renderOutlinePhaseRows(preservedPhases)
	}
	prepare := s.engine.PrepareContext
	if req.OutlineMode == "full" || req.OutlineMode == "extend" || req.OutlineMode == "replan_unfinished" {
		prepare = s.engine.PrepareOutline
	}
	responseController := http.NewResponseController(w)
	if err := responseController.SetWriteDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
		http.Error(w, "preview setup failed", http.StatusInternalServerError)
		return
	}
	restoreWriteDeadline := func() {
		if s.config.WriteTimeout > 0 {
			_ = responseController.SetWriteDeadline(time.Now().Add(s.config.WriteTimeout))
		}
	}
	res, err := prepare(ctx, state)
	if err != nil || res == nil {
		restoreWriteDeadline()
		status, response := classifyPreviewContextError(err)
		if res == nil && err == nil {
			status, response = classifyPreviewContextError(errors.New("preview context returned no state"))
		}
		writePreviewContextError(w, status, response)
		return
	}
	restoreWriteDeadline()
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	response := map[string]interface{}{
		"novel_id":       res.NovelID,
		"chapter_index":  res.ChapterIndex,
		"full_outline":   res.FullOutline,
		"outline":        res.Outline,
		"scene_card":     res.SceneCard,
		"context":        res.Context,
		"editor_notes":   res.EditorNotes,
		"manual_context": res.ManualContext,
	}
	if req.OutlineMode == "replan_unfinished" {
		response["preserved_outline"] = state.ReplanPreservedOutline
		response["generated_outline"] = res.FullOutline
		response["preserved_phases"] = outlinePhaseViewsFromRows(preservedPhases)
		response["generated_phases"] = outlinePhaseViewsFromAgent(res.ReplanGeneratedPlan)
		if preserved := strings.TrimSpace(state.ReplanPreservedOutline); preserved != "" {
			response["full_outline"] = preserved + "\n\n" + strings.TrimSpace(res.FullOutline)
		}
	}
	_ = json.NewEncoder(w).Encode(response)
}
