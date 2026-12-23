package memory

import "context"

// Embedder 定义了将文本转换为向量的能力接口
type Embedder interface {
	// EmbedText 将一段文本转换为高维向量 ([]float32)
	EmbedText(ctx context.Context, text string) ([]float32, error)

	// EmbedBatch 批量转换，提高效率
	EmbedBatch(ctx context.Context, texts []string) ([][]float32, error)
}

// MemoryEntry 代表一条存入向量库的记忆记录
type MemoryEntry struct {
	ID        string
	DedupeKey string
	NovelID   string
	Content   string
	Metadata  map[string]any
	Embedding []float32
}

type SearchOptions struct {
	CandidateLimit     int
	ResultLimit        int
	MinSimilarity      float32
	BeforeChapterIndex int
	// RecentCandidateLimit 指定候选窗口中「最新记忆」的保留条数（<=0 表示全部取最新）。
	// 超出部分从更早的合法记忆中均匀抽样，避免长篇小说早期记忆因只看最新 N 条而永远进不了候选。
	RecentCandidateLimit int
}

type SearchResult struct {
	Entry *MemoryEntry
	Score float32
}

// VectorStore 定义了向量数据库的存取接口 (Repository 模式)
type VectorStore interface {
	// Add 将记忆存入库中
	Add(ctx context.Context, entries []*MemoryEntry) error

	// Search 根据查询向量返回达到最低相关度的有序记忆
	Search(ctx context.Context, novelID string, queryVector []float32, options SearchOptions) ([]SearchResult, error)
}

// 伏笔回收状态：存于 memoryentry.metadata.foreshadow_status，缺省视为 open。
const (
	ForeshadowStatusOpen     = "open"
	ForeshadowStatusResolved = "resolved"
)

// ForeshadowEntry 是一条伏笔/悬念记忆的台账视图。
type ForeshadowEntry struct {
	ID           string
	Content      string
	ChapterIndex int
	Status       string // open / resolved
}

// ForeshadowStore 是伏笔台账的可选存储能力：实现该接口的 VectorStore 可以按章节边界
// 列出伏笔（不依赖向量相似度），供 Librarian 确定性注入“未回收伏笔”。
type ForeshadowStore interface {
	ListForeshadows(ctx context.Context, novelID string, beforeChapterIndex int) ([]ForeshadowEntry, error)
}

// ForeshadowResolution 表示一条伏笔已在某章正文中被回收（解答/兑现/收束）。
// ResolvedChapter 是回收章节的序号（用于展示），ChapterID 是回收章节的 ID（用于章节修改/删除时精确回滚）。
type ForeshadowResolution struct {
	ID              string
	ResolvedChapter int
	ChapterID       string
}

// ForeshadowResolver 是伏笔台账的可选写能力：实现该接口的 VectorStore 可以把被正文回收的伏笔
// 标记为 resolved，后续 Librarian 不再把它当作“未回收伏笔”注入。
type ForeshadowResolver interface {
	ResolveForeshadows(ctx context.Context, novelID string, resolutions []ForeshadowResolution) error
}

// ChapterSummary 是一章的剧情摘要（memoryentry.metadata.type = plot_summary）。
type ChapterSummary struct {
	ChapterIndex int
	Content      string
}

// ChapterSummaryStore 是可选存储能力：按章节顺序返回当前章之前的剧情摘要，
// 供 Librarian 确定性注入“前情回顾”（最近 N 章），不依赖向量相似度。
type ChapterSummaryStore interface {
	ListChapterSummaries(ctx context.Context, novelID string, beforeChapterIndex int) ([]ChapterSummary, error)
}

// KeywordMemoryStore 是可选存储能力：按实体名/关键词在当前章之前的记忆正文中做确定性命中，
// 不依赖向量相似度。专有名词（人名、地名、招式名）在 embedding 空间里区分度差，
// 纯向量检索容易漏掉关键前情；这里作为向量召回的补充，把命中关键词的旧记忆稳定捞回来。
type KeywordMemoryStore interface {
	SearchByKeywords(
		ctx context.Context,
		novelID string,
		keywords []string,
		beforeChapterIndex int,
		limit int,
	) ([]SearchResult, error)
}
