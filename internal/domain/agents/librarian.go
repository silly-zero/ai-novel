package agents

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ai-novel/studio/internal/domain/memory"
	domain "github.com/ai-novel/studio/internal/domain/novel"
)

type LibrarianConfig struct {
	SearchOptions      memory.SearchOptions
	MaxQueries         int
	MaxContextMemories int
}

// LibrarianAgent 是资料管理员，负责根据当前场景，从长期/短期记忆中检索资料
type LibrarianAgent struct {
	llm         LLMService
	embedder    memory.Embedder
	vectorStore memory.VectorStore
	charRepo    domain.CharacterRepository
	worldRepo   domain.WorldRepository
	config      LibrarianConfig
}

func NewLibrarianAgent(
	llm LLMService,
	emb memory.Embedder,
	vs memory.VectorStore,
	charRepo domain.CharacterRepository,
	worldRepo domain.WorldRepository,
	config LibrarianConfig,
) *LibrarianAgent {
	return &LibrarianAgent{
		llm:         llm,
		embedder:    emb,
		vectorStore: vs,
		charRepo:    charRepo,
		worldRepo:   worldRepo,
		config:      config,
	}
}

func (l *LibrarianAgent) Role() AgentRole {
	return RoleLibrarian
}

// RetrievalPlan 检索计划
type RetrievalPlan struct {
	CharacterNames []string `json:"character_names"` // 需要查询的角色名
	WorldSettings  []string `json:"world_settings"`  // 需要查询的世界观名称 (地理、武学等)
	SearchQueries  []string `json:"search_queries"`  // 针对向量库的优化查询句
}

type characterCatalog struct {
	byName   map[string]*domain.Character
	byID     map[string]*domain.Character
	allNames map[string]struct{}
	ordered  []*domain.Character
}

type worldCatalog struct {
	byName   map[string]*domain.WorldSetting
	allNames map[string]struct{}
	ordered  []*domain.WorldSetting
}

func (l *LibrarianAgent) Run(ctx context.Context, state *GenerationState) (*GenerationState, error) {
	if state.ChapterIndex <= 0 {
		return state, fmt.Errorf("librarian chapter index must be positive")
	}
	// 1. 如果没有基础组件，退回到简单模式
	if l.embedder == nil || l.vectorStore == nil || l.llm == nil {
		state.Context = "（暂无背景资料，请根据大纲自由发挥）"
		state.CanonConstraints = nil
		return state, nil
	}
	characterCatalog, err := l.loadCharacterCatalog(ctx, state.NovelID, state.ChapterIndex)
	if err != nil {
		return state, err
	}
	worldCatalog, err := l.loadWorldCatalog(ctx, state.NovelID, state.ChapterIndex)
	if err != nil {
		return state, err
	}

	// 2. 制定检索计划 (Query Rewriting)
	plan, err := l.makeRetrievalPlan(ctx, state)
	if err != nil {
		return state, fmt.Errorf("librarian retrieval plan: %w", err)
	}

	contextBuilder := strings.Builder{}
	canonConstraints := make([]CanonConstraint, 0)
	canonSeen := make(map[string]struct{})

	fragments := currentChapterRetrievalFragments(state)
	// 实体名扫描额外覆盖场景卡与上一章结尾原文：角色/地点出现在这些文本里也应当命中角色卡与账本约束。
	// 这些额外文本不参与检索计划提示词与确定性向量查询，避免挤占契约与接力的查询预算。
	entityFragments := append(append([]string(nil), fragments...), currentChapterEntityScanFragments(state)...)
	characters := resolveCharacters(plan.CharacterNames, characterCatalog.byName)
	settings := resolveWorldSettings(plan.WorldSettings, worldCatalog.byName)
	characters, settings = appendDeterministicEntities(
		characters,
		settings,
		entityFragments,
		characterCatalog,
		worldCatalog,
	)
	seedIDs := make(map[string]bool, len(characters))
	for _, character := range characters {
		if id := strings.TrimSpace(character.ID); id != "" {
			seedIDs[id] = true
		}
	}

	if len(characters) > 0 {
		contextBuilder.WriteString("【相关角色卡】\n")
		for _, character := range characters {
			writeCharacterLedgerEntry(&contextBuilder, character)
			appendCharacterCanonConstraints(&canonConstraints, canonSeen, character)
		}
		contextBuilder.WriteString("\n")
	}

	if l.charRepo != nil && len(seedIDs) > 0 {
		rels, err := l.charRepo.ListRelationshipsBeforeChapter(ctx, state.NovelID, state.ChapterIndex)
		if err != nil {
			return state, fmt.Errorf("librarian list relationships: %w", err)
		}
		if len(rels) > 0 {
			sort.SliceStable(rels, func(i, j int) bool {
				return relationshipSortKey(rels[i]) < relationshipSortKey(rels[j])
			})
			relationshipBuilder := strings.Builder{}
			neighborIDs := make([]string, 0)
			neighborSeen := make(map[string]struct{})
			relationshipSeen := make(map[string]struct{})
			added := 0
			for _, rel := range rels {
				if rel == nil || rel.SourceCharacter == nil || rel.TargetCharacter == nil {
					continue
				}

				sID := strings.TrimSpace(rel.SourceCharacter.ID)
				tID := strings.TrimSpace(rel.TargetCharacter.ID)
				if sID == "" || tID == "" || !(seedIDs[sID] || seedIDs[tID]) {
					continue
				}

				source := characterCatalog.byID[sID]
				target := characterCatalog.byID[tID]
				if source == nil || target == nil {
					continue
				}
				sName := strings.TrimSpace(source.Name)
				tName := strings.TrimSpace(target.Name)
				relationshipKey := strings.Join([]string{
					sID,
					tID,
					strings.TrimSpace(rel.RelationType),
					strings.TrimSpace(rel.Description),
				}, "\x00")
				if _, exists := relationshipSeen[relationshipKey]; exists {
					continue
				}
				relationshipSeen[relationshipKey] = struct{}{}

				relationshipBuilder.WriteString(fmt.Sprintf("- %s --(%s)--> %s：%s\n", sName, rel.RelationType, tName, rel.Description))
				appendRelationshipCanonConstraint(&canonConstraints, canonSeen, &domain.Relationship{
					ID:              rel.ID,
					NovelID:         rel.NovelID,
					SourceCharacter: source,
					TargetCharacter: target,
					RelationType:    rel.RelationType,
					Description:     rel.Description,
				})
				for _, character := range []*domain.Character{source, target} {
					id := strings.TrimSpace(character.ID)
					if seedIDs[id] {
						continue
					}
					if _, exists := neighborSeen[id]; !exists {
						neighborSeen[id] = struct{}{}
						neighborIDs = append(neighborIDs, id)
					}
				}
				added++
				if added >= 10 {
					break
				}
			}

			if added > 0 {
				contextBuilder.WriteString("【角色关系网】\n")
				contextBuilder.WriteString(relationshipBuilder.String())
				contextBuilder.WriteString("\n")

				contextBuilder.WriteString("【关系相关角色卡】\n")
				addedCards := 0
				for _, id := range neighborIDs {
					character := characterCatalog.byID[id]
					if character != nil {
						writeCharacterLedgerEntry(&contextBuilder, character)
						appendCharacterCanonConstraints(&canonConstraints, canonSeen, character)
						addedCards++
						if addedCards >= 8 {
							break
						}
					}
				}
				contextBuilder.WriteString("\n")
			}
		}
	}

	if len(settings) > 0 {
		contextBuilder.WriteString("【世界观设定】\n")
		for _, setting := range settings {
			writeWorldLedgerEntry(&contextBuilder, setting)
			appendWorldCanonConstraints(&canonConstraints, canonSeen, setting)
		}
		contextBuilder.WriteString("\n")
	}

	// 5. 检索历史记忆 (向量检索)
	queryCandidates := make([]string, 0, 1+len(plan.SearchQueries))
	if anchor := deterministicRetrievalQuery(fragments); anchor != "" {
		queryCandidates = append(queryCandidates, anchor)
	}
	queryCandidates = append(queryCandidates, plan.SearchQueries...)
	queries := uniqueLimitedStrings(queryCandidates, l.config.MaxQueries)

	bestByContent := make(map[string]rankedMemory)
	memoryOrder := 0
	if len(queries) > 0 {
		queryVectors, err := l.embedder.EmbedBatch(ctx, queries)
		if err != nil {
			return state, fmt.Errorf("librarian embed queries: %w", err)
		}
		if len(queryVectors) != len(queries) {
			return state, fmt.Errorf("librarian embed queries: got %d vectors for %d queries", len(queryVectors), len(queries))
		}

		searchOptions := l.config.SearchOptions
		searchOptions.BeforeChapterIndex = state.ChapterIndex
		for index, queryVector := range queryVectors {
			results, searchErr := l.vectorStore.Search(ctx, state.NovelID, queryVector, searchOptions)
			if searchErr != nil {
				return state, fmt.Errorf("librarian search query %d: %w", index, searchErr)
			}
			for _, result := range results {
				if result.Entry == nil || math.IsNaN(float64(result.Score)) ||
					math.IsInf(float64(result.Score), 0) || result.Score < l.config.SearchOptions.MinSimilarity {
					continue
				}
				content := strings.TrimSpace(result.Entry.Content)
				if content == "" {
					continue
				}
				current, exists := bestByContent[content]
				if !exists {
					bestByContent[content] = rankedMemory{result: result, order: memoryOrder}
					memoryOrder++
				} else if memoryResultLess(result, current.result) {
					current.result = result
					bestByContent[content] = current
				}
			}
		}
	}

	// 5b. 确定性关键词召回：用当前章相关实体名（角色名/别称/世界设定名）在历史记忆正文中直接命中。
	// 专有名词在 embedding 空间里区分度差，纯向量检索容易漏掉关键前情；命中结果与向量结果合并参与统一排序。
	if keywordStore, ok := l.vectorStore.(memory.KeywordMemoryStore); ok {
		keywords := keywordMemoryKeywords(characters, settings)
		if len(keywords) > 0 {
			keywordResults, keywordErr := keywordStore.SearchByKeywords(
				ctx,
				state.NovelID,
				keywords,
				state.ChapterIndex,
				maxKeywordMemoryResults,
			)
			if keywordErr != nil {
				return state, fmt.Errorf("librarian keyword search: %w", keywordErr)
			}
			for _, result := range keywordResults {
				if result.Entry == nil {
					continue
				}
				content := strings.TrimSpace(result.Entry.Content)
				if content == "" {
					continue
				}
				result.Score = keywordMemorySimilarity(result.Score)
				if result.Score <= 0 {
					continue
				}
				current, exists := bestByContent[content]
				if !exists {
					bestByContent[content] = rankedMemory{result: result, order: memoryOrder}
					memoryOrder++
				} else if memoryResultLess(result, current.result) {
					current.result = result
					bestByContent[content] = current
				}
			}
		}
	}

	memories := make([]rankedMemory, 0, len(bestByContent))
	for _, result := range bestByContent {
		memories = append(memories, result)
	}
	sort.SliceStable(memories, func(i, j int) bool {
		if memoryResultLess(memories[i].result, memories[j].result) {
			return true
		}
		if memoryResultLess(memories[j].result, memories[i].result) {
			return false
		}
		return memories[i].order < memories[j].order
	})
	if len(memories) > l.config.MaxContextMemories {
		memories = selectDiverseMemories(memories, l.config.MaxContextMemories)
	}
	if len(memories) > 0 {
		contextBuilder.WriteString("【前情提要与伏笔】\n")
		for _, ranked := range memories {
			label := memoryTypeLabel(ranked.result.Entry)
			if label != "" {
				fmt.Fprintf(&contextBuilder, "- [%s] %s\n", label, strings.TrimSpace(ranked.result.Entry.Content))
			} else {
				fmt.Fprintf(&contextBuilder, "- %s\n", strings.TrimSpace(ranked.result.Entry.Content))
			}
		}
	}

	// 6. 前情回顾：确定性注入最近若干章的剧情摘要（按章节从旧到新），不依赖向量相似度。
	// 长篇小说写到几十章后，模型对前情逐渐模糊；最近几章的摘要比只靠检索更稳。
	if summaryStore, ok := l.vectorStore.(memory.ChapterSummaryStore); ok {
		summaries, summaryErr := summaryStore.ListChapterSummaries(ctx, state.NovelID, state.ChapterIndex)
		if summaryErr != nil {
			return state, fmt.Errorf("librarian list chapter summaries: %w", summaryErr)
		}
		if len(summaries) > maxInjectedRecapSummaries {
			summaries = summaries[len(summaries)-maxInjectedRecapSummaries:]
		}
		if len(summaries) > 0 {
			contextBuilder.WriteString("【前情回顾（最近章节摘要）】\n")
			for _, summary := range summaries {
				fmt.Fprintf(&contextBuilder, "- [第%d章] %s\n", summary.ChapterIndex, strings.TrimSpace(summary.Content))
			}
			contextBuilder.WriteString("\n")
		}
	}

	// 7. 伏笔台账：确定性列出当前章之前尚未回收的伏笔，按章节从旧到新注入。
	// 只靠向量检索容易漏掉早期埋下的伏笔；这里不依赖相似度，保证“埋了就要记得”。
	if foreshadowStore, ok := l.vectorStore.(memory.ForeshadowStore); ok {
		foreshadows, foreshadowErr := foreshadowStore.ListForeshadows(ctx, state.NovelID, state.ChapterIndex)
		if foreshadowErr != nil {
			return state, fmt.Errorf("librarian list foreshadows: %w", foreshadowErr)
		}
		open := make([]memory.ForeshadowEntry, 0, len(foreshadows))
		for _, entry := range foreshadows {
			if entry.Status == memory.ForeshadowStatusResolved {
				continue
			}
			if strings.TrimSpace(entry.Content) == "" {
				continue
			}
			open = append(open, entry)
		}
		open = selectForeshadowsForInjection(open, maxInjectedForeshadows)
		if len(open) > 0 {
			contextBuilder.WriteString("【未回收伏笔台账】\n")
			for _, entry := range open {
				if entry.ChapterIndex > 0 {
					fmt.Fprintf(&contextBuilder, "- [第%d章埋设] %s\n", entry.ChapterIndex, strings.TrimSpace(entry.Content))
				} else {
					fmt.Fprintf(&contextBuilder, "- %s\n", strings.TrimSpace(entry.Content))
				}
			}
			contextBuilder.WriteString("\n")
		}
	}

	state.Context = contextBuilder.String()
	state.CanonConstraints = canonConstraints
	return state, nil
}

// maxKeywordMemoryResults 是确定性关键词召回的单次上限。
// 关键词命中不依赖相似度阈值，作为向量召回的补充；上限避免旧记忆灌满上下文。
const maxKeywordMemoryResults = 8

// keywordMemoryKeywords 收集当前章相关实体名（角色名/别称/世界设定名），供确定性关键词召回使用。
// 只取规范名与已登记的别称，不扫描原文，避免噪声词命中无关记忆。
func keywordMemoryKeywords(
	characters []*domain.Character,
	settings []*domain.WorldSetting,
) []string {
	keywords := make([]string, 0, len(characters)*2+len(settings))
	seen := make(map[string]struct{}, len(characters)*2+len(settings))
	appendKeyword := func(value string) {
		value = strings.TrimSpace(value)
		if value == "" {
			return
		}
		if _, exists := seen[value]; exists {
			return
		}
		seen[value] = struct{}{}
		keywords = append(keywords, value)
	}
	for _, character := range characters {
		if character == nil {
			continue
		}
		appendKeyword(character.Name)
		for _, alias := range character.Aliases {
			appendKeyword(alias)
		}
	}
	for _, setting := range settings {
		if setting == nil {
			continue
		}
		appendKeyword(setting.Name)
	}
	return keywords
}

// keywordMemorySimilarity 把关键词命中数（1..N）映射到与向量相似度同一量纲（0..1），
// 便于两类结果合并排序：命中 1 个关键词约等于 0.7 相似度，命中越多越接近 1。
func keywordMemorySimilarity(hits float32) float32 {
	if hits <= 0 {
		return 0
	}
	return 1 - 0.6/(hits+1)
}

// maxInjectedForeshadows 是单次生成注入的未回收伏笔上限，避免长篇小说伏笔无限累积撑爆上下文。
const maxInjectedForeshadows = 12

// selectForeshadowsForInjection 在未回收伏笔超过上限时优先保留最早埋设的条目：
// 越早埋下的伏笔越容易被遗忘、越需要提醒；最新埋设的伏笔通常与近期剧情上下文相邻，最不容易丢。
// 保持从旧到新的顺序，便于模型按时间线理解伏笔。
func selectForeshadowsForInjection(open []memory.ForeshadowEntry, limit int) []memory.ForeshadowEntry {
	if limit <= 0 || len(open) <= limit {
		return open
	}
	newestCount := limit / 4
	oldestCount := limit - newestCount
	selected := make([]memory.ForeshadowEntry, 0, limit)
	selected = append(selected, open[:oldestCount]...)
	selected = append(selected, open[len(open)-newestCount:]...)
	return selected
}

// maxInjectedRecapSummaries 是单次生成注入的最近章节摘要条数上限。
const maxInjectedRecapSummaries = 6

// selectDiverseMemories 在按相似度排序的候选中优先保证每种记忆类型至少入选一条，
// 再用剩余名额按原顺序补齐，避免同一章的多条同类事实占满上下文、挤掉伏笔或角色状态。
// 没有 type 元数据（旧记忆）的条目视为无类型，按原顺序参与补齐。
func selectDiverseMemories(memories []rankedMemory, limit int) []rankedMemory {
	if limit <= 0 || len(memories) <= limit {
		return memories
	}
	selected := make([]rankedMemory, 0, limit)
	selectedIndex := make(map[int]bool, limit)
	seenType := make(map[string]bool)
	for index, ranked := range memories {
		kind := memoryTypeOf(ranked.result.Entry)
		if kind == "" || seenType[kind] {
			continue
		}
		seenType[kind] = true
		selected = append(selected, ranked)
		selectedIndex[index] = true
		if len(selected) == limit {
			return selected
		}
	}
	for index, ranked := range memories {
		if selectedIndex[index] {
			continue
		}
		selected = append(selected, ranked)
		if len(selected) == limit {
			break
		}
	}
	return selected
}

func memoryTypeOf(entry *memory.MemoryEntry) string {
	if entry == nil || entry.Metadata == nil {
		return ""
	}
	value, ok := entry.Metadata["type"].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(value)
}

func memoryTypeLabel(entry *memory.MemoryEntry) string {
	switch memoryTypeOf(entry) {
	case MemoryTypeEvent:
		return "事件"
	case MemoryTypeCharacter:
		return "角色"
	case MemoryTypeRelationship:
		return "关系"
	case MemoryTypeWorld:
		return "设定"
	case MemoryTypeForeshadow:
		return "伏笔"
	default:
		return ""
	}
}

func (l *LibrarianAgent) loadCharacterCatalog(
	ctx context.Context,
	novelID string,
	chapterIndex int,
) (characterCatalog, error) {
	catalog := characterCatalog{
		byName:   make(map[string]*domain.Character),
		byID:     make(map[string]*domain.Character),
		allNames: make(map[string]struct{}),
	}
	if l.charRepo == nil {
		return catalog, nil
	}
	characters, err := l.charRepo.ListCharactersBeforeChapter(ctx, novelID, chapterIndex)
	if err != nil {
		return catalog, fmt.Errorf("librarian list characters: %w", err)
	}
	counts := make(map[string]int)
	for _, character := range characters {
		if character != nil {
			if name := strings.TrimSpace(character.Name); name != "" {
				counts[name]++
				catalog.allNames[name] = struct{}{}
				catalog.ordered = append(catalog.ordered, character)
			}
		}
	}
	sort.SliceStable(catalog.ordered, func(i, j int) bool {
		leftName := strings.TrimSpace(catalog.ordered[i].Name)
		rightName := strings.TrimSpace(catalog.ordered[j].Name)
		if leftName != rightName {
			return leftName < rightName
		}
		return catalog.ordered[i].ID < catalog.ordered[j].ID
	})
	for _, character := range catalog.ordered {
		name := strings.TrimSpace(character.Name)
		if counts[name] == 1 {
			catalog.byName[name] = character
			if id := strings.TrimSpace(character.ID); id != "" {
				catalog.byID[id] = character
			}
		}
	}
	return catalog, nil
}

func (l *LibrarianAgent) loadWorldCatalog(
	ctx context.Context,
	novelID string,
	chapterIndex int,
) (worldCatalog, error) {
	catalog := worldCatalog{
		byName:   make(map[string]*domain.WorldSetting),
		allNames: make(map[string]struct{}),
	}
	if l.worldRepo == nil {
		return catalog, nil
	}
	settings, err := l.worldRepo.ListWorldSettingsBeforeChapter(ctx, novelID, chapterIndex)
	if err != nil {
		return catalog, fmt.Errorf("librarian list world settings: %w", err)
	}
	counts := make(map[string]int)
	for _, setting := range settings {
		if setting != nil {
			if name := strings.TrimSpace(setting.Name); name != "" {
				counts[name]++
				catalog.allNames[name] = struct{}{}
				catalog.ordered = append(catalog.ordered, setting)
			}
		}
	}
	sort.SliceStable(catalog.ordered, func(i, j int) bool {
		leftName := strings.TrimSpace(catalog.ordered[i].Name)
		rightName := strings.TrimSpace(catalog.ordered[j].Name)
		if leftName != rightName {
			return leftName < rightName
		}
		return catalog.ordered[i].ID < catalog.ordered[j].ID
	})
	for _, setting := range catalog.ordered {
		name := strings.TrimSpace(setting.Name)
		if counts[name] == 1 {
			catalog.byName[name] = setting
		}
	}
	return catalog, nil
}

func resolveCharacters(names []string, byName map[string]*domain.Character) []*domain.Character {
	characters := make([]*domain.Character, 0, len(names))
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		character := byName[name]
		if character == nil {
			continue
		}
		if _, exists := seen[name]; exists {
			continue
		}
		seen[name] = struct{}{}
		characters = append(characters, character)
	}
	return characters
}

func resolveWorldSettings(names []string, byName map[string]*domain.WorldSetting) []*domain.WorldSetting {
	settings := make([]*domain.WorldSetting, 0, len(names))
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		setting := byName[name]
		if setting == nil {
			continue
		}
		if _, exists := seen[name]; exists {
			continue
		}
		seen[name] = struct{}{}
		settings = append(settings, setting)
	}
	return settings
}

const deterministicRetrievalQueryMaxRunes = 1000

func deterministicRetrievalQuery(fragments []string) string {
	query := strings.Join(fragments, "；")
	if utf8.RuneCountInString(query) <= deterministicRetrievalQueryMaxRunes {
		return query
	}
	runes := []rune(query)
	return string(runes[:deterministicRetrievalQueryMaxRunes])
}

func currentChapterRetrievalFragments(state *GenerationState) []string {
	fragments := make([]string, 0, 8+len(state.ChapterContract.MustHappen)+len(state.PreviousContinuity.OpenLoops))
	appendFragment := func(value string) {
		if value = strings.TrimSpace(value); value != "" {
			fragments = append(fragments, value)
		}
	}
	if state.ChapterContract.IsEmpty() {
		appendFragment(state.Outline)
	} else {
		appendFragment(state.ChapterContract.Goal)
		for _, event := range state.ChapterContract.MustHappen {
			appendFragment(event)
		}
		appendFragment(state.ChapterContract.EndState)
	}
	appendFragment(state.MainlineBeat.CurrentEvent)
	appendFragment(state.PreviousContinuity.LastBeat)
	for _, openLoop := range state.PreviousContinuity.OpenLoops {
		appendFragment(openLoop)
	}
	appendFragment(state.PreviousContinuity.NextAction)
	appendFragment(state.ManualContext)
	return fragments
}

// currentChapterEntityScanFragments 返回用于确定性实体名匹配的额外文本：
// 场景卡和上一章结尾原文。角色/地点如果在场景卡或上一章结尾中出现、但没有写进本章契约，
// 只靠契约片段会漏掉它们的角色卡和账本约束，导致 Writer 看不到当前状态、Reviewer 也无从校验 OOC。
// 这些文本不进入检索计划提示词（见 currentChapterRetrievalFragments 的保守范围），只做实体名扫描；
// 上一章结尾原文按尾部截取，避免整段长文拉长匹配时间。
func currentChapterEntityScanFragments(state *GenerationState) []string {
	fragments := make([]string, 0, 2)
	if sceneCard := strings.TrimSpace(state.SceneCard); sceneCard != "" {
		fragments = append(fragments, sceneCard)
	}
	if tail := strings.TrimSpace(state.PreviousChapterTail); tail != "" {
		fragments = append(fragments, lastRunes(tail, maxEntityScanTailRunes))
	}
	return fragments
}

// maxEntityScanTailRunes 是实体扫描时上一章结尾原文的最大长度（rune）。
const maxEntityScanTailRunes = 2000

func lastRunes(value string, limit int) string {
	if limit <= 0 {
		return value
	}
	runes := []rune(value)
	if len(runes) > limit {
		runes = runes[len(runes)-limit:]
	}
	return string(runes)
}

type retrievalEntityCandidate struct {
	name      string
	character *domain.Character
	setting   *domain.WorldSetting
}

func appendDeterministicEntities(
	characters []*domain.Character,
	settings []*domain.WorldSetting,
	fragments []string,
	characterCatalog characterCatalog,
	worldCatalog worldCatalog,
) ([]*domain.Character, []*domain.WorldSetting) {
	candidates := deterministicEntityCandidates(characterCatalog, worldCatalog)
	characterSeen := make(map[string]struct{}, len(characters))
	for _, character := range characters {
		characterSeen[strings.TrimSpace(character.Name)] = struct{}{}
	}
	settingSeen := make(map[string]struct{}, len(settings))
	for _, setting := range settings {
		settingSeen[strings.TrimSpace(setting.Name)] = struct{}{}
	}

	for _, fragment := range fragments {
		for offset := 0; offset < len(fragment); {
			matched := false
			for _, candidate := range candidates {
				if !entityNameMatchesAt(fragment, offset, candidate.name) {
					continue
				}
				if candidate.character != nil {
					canonicalName := strings.TrimSpace(candidate.character.Name)
					if _, exists := characterSeen[canonicalName]; !exists {
						characterSeen[canonicalName] = struct{}{}
						characters = append(characters, candidate.character)
					}
				} else if _, exists := settingSeen[candidate.name]; !exists {
					settingSeen[candidate.name] = struct{}{}
					settings = append(settings, candidate.setting)
				}
				offset += len(candidate.name)
				matched = true
				break
			}
			if !matched {
				_, size := utf8.DecodeRuneInString(fragment[offset:])
				offset += size
			}
		}
	}
	return characters, settings
}

func deterministicEntityCandidates(characterCatalog characterCatalog, worldCatalog worldCatalog) []retrievalEntityCandidate {
	candidates := make([]retrievalEntityCandidate, 0, len(characterCatalog.byName)+len(worldCatalog.byName))
	// 统计所有实体名（含别名）的出现次数，用于判断某个名字是否歧义。
	nameCounts := make(map[string]int, len(characterCatalog.allNames)+len(worldCatalog.allNames))
	for name := range characterCatalog.allNames {
		nameCounts[name]++
	}
	for name := range worldCatalog.allNames {
		nameCounts[name]++
	}
	for _, character := range characterCatalog.byName {
		for _, alias := range character.Aliases {
			alias = strings.TrimSpace(alias)
			if alias != "" {
				nameCounts[alias]++
			}
		}
	}
	ambiguousName := func(name string) bool {
		if nameCounts[name] > 1 {
			return true
		}
		_, inWorld := worldCatalog.allNames[name]
		return inWorld
	}
	for name, character := range characterCatalog.byName {
		if ambiguousName(name) || unsafeSingleRuneName(name) {
			continue
		}
		candidates = append(candidates, retrievalEntityCandidate{name: name, character: character})
		for _, alias := range character.Aliases {
			alias = strings.TrimSpace(alias)
			if alias == "" || alias == name || ambiguousName(alias) || unsafeSingleRuneName(alias) {
				continue
			}
			candidates = append(candidates, retrievalEntityCandidate{name: alias, character: character})
		}
	}
	for name, setting := range worldCatalog.byName {
		if _, ambiguous := characterCatalog.allNames[name]; ambiguous || unsafeSingleRuneName(name) {
			continue
		}
		candidates = append(candidates, retrievalEntityCandidate{name: name, setting: setting})
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		leftLength := utf8.RuneCountInString(candidates[i].name)
		rightLength := utf8.RuneCountInString(candidates[j].name)
		if leftLength != rightLength {
			return leftLength > rightLength
		}
		return candidates[i].name < candidates[j].name
	})
	return candidates
}

func unsafeSingleRuneName(name string) bool {
	if utf8.RuneCountInString(name) != 1 {
		return false
	}
	r, _ := utf8.DecodeRuneInString(name)
	return r > unicode.MaxASCII
}

func entityNameMatchesAt(text string, offset int, name string) bool {
	if !strings.HasPrefix(text[offset:], name) {
		return false
	}
	first, _ := utf8.DecodeRuneInString(name)
	if isASCIIIdentifierRune(first) && offset > 0 {
		left, _ := utf8.DecodeLastRuneInString(text[:offset])
		if isASCIIIdentifierRune(left) {
			return false
		}
	}
	last, _ := utf8.DecodeLastRuneInString(name)
	end := offset + len(name)
	if isASCIIIdentifierRune(last) && end < len(text) {
		right, _ := utf8.DecodeRuneInString(text[end:])
		if isASCIIIdentifierRune(right) {
			return false
		}
	}
	return true
}

func isASCIIIdentifierRune(r rune) bool {
	return r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
}

func writeCharacterLedgerEntry(builder *strings.Builder, character *domain.Character) {
	fmt.Fprintf(
		builder,
		"- %s: 静态档案(性别:%s, 年龄:%d, 外貌:%s, 性格:%s, 背景:%s)",
		character.Name,
		character.Gender,
		character.Age,
		character.Appearance,
		character.Personality,
		character.Background,
	)
	if aliases := characterAliasesText(character.Aliases); aliases != "" {
		fmt.Fprintf(builder, "; 别称:%s", aliases)
	}
	if currentStatus := strings.TrimSpace(character.CurrentStatus); currentStatus != "" {
		fmt.Fprintf(builder, "; 当前状态:%s", currentStatus)
	}
	builder.WriteString("\n")
}

// characterAliasesText 返回去空白后的别称，用顿号连接；空则返回空串。
func characterAliasesText(aliases []string) string {
	cleaned := make([]string, 0, len(aliases))
	for _, alias := range aliases {
		if alias = strings.TrimSpace(alias); alias != "" {
			cleaned = append(cleaned, alias)
		}
	}
	return strings.Join(cleaned, "、")
}

func writeWorldLedgerEntry(builder *strings.Builder, setting *domain.WorldSetting) {
	fmt.Fprintf(builder, "- [%s] %s: 静态说明:%s", setting.Category, setting.Name, setting.Description)
	if currentState := strings.TrimSpace(setting.CurrentState); currentState != "" {
		fmt.Fprintf(builder, "; 当前状态:%s", currentState)
	}
	builder.WriteString("\n")
}

func appendCharacterCanonConstraints(
	constraints *[]CanonConstraint,
	seen map[string]struct{},
	character *domain.Character,
) {
	if character == nil || strings.TrimSpace(character.Name) == "" {
		return
	}
	name := strings.TrimSpace(character.Name)
	staticParts := make([]string, 0, 6)
	if gender := strings.TrimSpace(character.Gender); gender != "" {
		staticParts = append(staticParts, "性别:"+gender)
	}
	if character.Age > 0 {
		staticParts = append(staticParts, fmt.Sprintf("年龄:%d", character.Age))
	}
	for _, field := range []struct {
		label string
		value string
	}{
		{label: "外貌", value: character.Appearance},
		{label: "性格", value: character.Personality},
		{label: "背景", value: character.Background},
	} {
		if value := strings.TrimSpace(field.value); value != "" {
			staticParts = append(staticParts, field.label+":"+value)
		}
	}
	if len(staticParts) > 0 {
		appendCanonConstraint(constraints, seen, CanonConstraint{
			Kind:      "character_static",
			Subject:   name,
			Statement: fmt.Sprintf("角色%s的静态档案：%s", name, strings.Join(staticParts, "；")),
		})
	}
	if status := strings.TrimSpace(character.CurrentStatus); status != "" {
		appendCanonConstraint(constraints, seen, CanonConstraint{
			Kind:      "character_current_status",
			Subject:   name,
			Statement: fmt.Sprintf("角色%s当前状态：%s", name, status),
		})
	}
}

func relationshipSortKey(relationship *domain.Relationship) string {
	if relationship == nil || relationship.SourceCharacter == nil || relationship.TargetCharacter == nil {
		return ""
	}
	return strings.Join([]string{
		strings.TrimSpace(relationship.SourceCharacter.Name),
		strings.TrimSpace(relationship.TargetCharacter.Name),
		strings.TrimSpace(relationship.RelationType),
		strings.TrimSpace(relationship.Description),
		strings.TrimSpace(relationship.ID),
	}, "\x00")
}

func appendRelationshipCanonConstraint(
	constraints *[]CanonConstraint,
	seen map[string]struct{},
	relationship *domain.Relationship,
) {
	if relationship == nil || relationship.SourceCharacter == nil || relationship.TargetCharacter == nil {
		return
	}
	source := strings.TrimSpace(relationship.SourceCharacter.Name)
	target := strings.TrimSpace(relationship.TargetCharacter.Name)
	relationType := strings.TrimSpace(relationship.RelationType)
	if source == "" || target == "" || relationType == "" {
		return
	}
	statement := fmt.Sprintf("角色关系：%s与%s是%s", source, target, relationType)
	if description := strings.TrimSpace(relationship.Description); description != "" {
		statement += "；" + description
	}
	appendCanonConstraint(constraints, seen, CanonConstraint{
		Kind:      "character_relationship",
		Subject:   fmt.Sprintf("%s->%s[%s]", source, target, relationType),
		Statement: statement,
	})
}

func appendWorldCanonConstraints(
	constraints *[]CanonConstraint,
	seen map[string]struct{},
	setting *domain.WorldSetting,
) {
	if setting == nil || strings.TrimSpace(setting.Name) == "" {
		return
	}
	name := strings.TrimSpace(setting.Name)
	if description := strings.TrimSpace(setting.Description); description != "" {
		appendCanonConstraint(constraints, seen, CanonConstraint{
			Kind:      "world_static",
			Subject:   name,
			Statement: fmt.Sprintf("世界设定%s的静态说明：%s", name, description),
		})
	}
	if currentState := strings.TrimSpace(setting.CurrentState); currentState != "" {
		appendCanonConstraint(constraints, seen, CanonConstraint{
			Kind:      "world_current_state",
			Subject:   name,
			Statement: fmt.Sprintf("世界设定%s当前状态：%s", name, currentState),
		})
	}
}

func appendCanonConstraint(
	constraints *[]CanonConstraint,
	seen map[string]struct{},
	constraint CanonConstraint,
) {
	if strings.TrimSpace(constraint.Statement) == "" {
		return
	}
	key := constraint.Kind + "\x00" + constraint.Subject
	if _, exists := seen[key]; exists {
		return
	}
	seen[key] = struct{}{}
	*constraints = append(*constraints, constraint)
}

type rankedMemory struct {
	result memory.SearchResult
	order  int
}

func uniqueLimitedStrings(values []string, limit int) []string {
	if limit <= 0 {
		return nil
	}
	result := make([]string, 0, min(len(values), limit))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
		if len(result) == limit {
			break
		}
	}
	return result
}

func memoryResultLess(left, right memory.SearchResult) bool {
	if left.Score != right.Score {
		return left.Score > right.Score
	}
	return left.Entry.ID < right.Entry.ID
}

func (l *LibrarianAgent) makeRetrievalPlan(ctx context.Context, state *GenerationState) (*RetrievalPlan, error) {
	systemPrompt := promptText(librarianPlanPrompt)

	fragments := currentChapterRetrievalFragments(state)
	userPrompt := "【当前章正向资料】\n"
	if len(fragments) == 0 {
		userPrompt += "（未提供）\n"
	} else {
		for _, fragment := range fragments {
			userPrompt += "- " + fragment + "\n"
		}
	}
	userPrompt += "\n请输出检索计划："

	plan, err := generateStructuredObjectResponse(
		ctx,
		l.llm,
		"librarian",
		systemPrompt,
		userPrompt,
		decodeJSON[RetrievalPlan],
		validateRetrievalPlan,
	)
	if err != nil {
		return nil, err
	}
	return &plan, nil
}

func validateRetrievalPlan(plan *RetrievalPlan) error {
	for _, field := range []struct {
		name   string
		values *[]string
	}{
		{name: "character_names", values: &plan.CharacterNames},
		{name: "world_settings", values: &plan.WorldSettings},
		{name: "search_queries", values: &plan.SearchQueries},
	} {
		for index := range *field.values {
			(*field.values)[index] = strings.TrimSpace((*field.values)[index])
			if (*field.values)[index] == "" {
				return fmt.Errorf("%s[%d] must not be blank", field.name, index)
			}
		}
	}
	return nil
}
