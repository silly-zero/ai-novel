package api

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"entgo.io/ent/dialect/sql"
	"github.com/ai-novel/studio/ent"
	"github.com/ai-novel/studio/ent/chapter"
	"github.com/ai-novel/studio/ent/characterstateversion"
	"github.com/ai-novel/studio/ent/memoryentry"
	"github.com/ai-novel/studio/ent/novel"
	"github.com/ai-novel/studio/ent/predicate"
	"github.com/ai-novel/studio/ent/relationshipstateversion"
	"github.com/ai-novel/studio/ent/worldstateversion"
	"github.com/ai-novel/studio/internal/domain/agents"
	domain "github.com/ai-novel/studio/internal/domain/novel"
	databaseinfra "github.com/ai-novel/studio/internal/infrastructure/database"
)

type generationChapterTarget struct {
	ID                  int
	NovelID             int
	Title               string
	Content             string
	WordCount           int
	Order               int
	Status              string
	DerivedStatus       string
	DerivedGenerationID string
	LastBeat            string
	OpenLoops           []string
	NextAction          string
	PreviousContinuity  agents.ContinuityPacket
	PreviousChapterTail string
	RecentChapterTexts  []string
	UpdatedAt           time.Time
	NovelUpdatedAt      time.Time
	isNew               bool
	skipFollowingStale  bool
}

type generationChapterStore interface {
	Prepare(context.Context, int, int, int) (*generationChapterTarget, error)
	Save(context.Context, *generationChapterTarget, *agents.GenerationState) (int, error)
}

type eventGenerationChapterStore interface {
	SaveEvent(context.Context, []*generationChapterTarget, string, []string) ([]int, error)
}

type entGenerationChapterStore struct {
	client *ent.Client
}

// maxPreviousChapterTailRunes 是注入下一章的上一章结尾原文长度上限（rune）。
// 500 字只有两段左右，Writer 往往接不上上一章的语感、节奏和现场细节；
// 提高到 2000 字（约 4-5 段）对章首承接和文风连续帮助明显，成本只多几百 token。
const maxPreviousChapterTailRunes = 2000

// maxRecentChapterTexts 是跨章重复检测时回看的历史章节数量上限。
const maxRecentChapterTexts = 3

// recentChapterContents 返回 targetOrder 之前最近若干章的正文（从旧到新），供跨章重复检测使用。
// 找不到的章节静默跳过；读取失败不阻断生成，只返回已读到的部分。
func recentChapterContents(
	ctx context.Context,
	novelID int,
	targetOrder int,
	lookup generationPreviousChapterLookup,
) []string {
	if targetOrder <= 1 || lookup == nil {
		return nil
	}
	start := targetOrder - maxRecentChapterTexts
	if start < 1 {
		start = 1
	}
	texts := make([]string, 0, targetOrder-start)
	for order := start; order < targetOrder; order++ {
		previous, err := lookup(ctx, novelID, order)
		if err != nil || previous == nil {
			continue
		}
		if strings.TrimSpace(previous.Content) == "" {
			continue
		}
		texts = append(texts, previous.Content)
	}
	return texts
}

type previousChapterContext struct {
	packet agents.ContinuityPacket
	tail   string
}

var (
	errGenerationChapterChanged          = errors.New("chapter changed during generation")
	errGenerationPreviousChapterMissing  = errors.New("previous chapter is required before generation")
	errChapterOrderOccupied              = errors.New("chapter order is already occupied")
	errChapterHasSuccessor               = errors.New("chapter has a successor and cannot be moved or deleted")
	errGenerationEarlierChapterStale     = errors.New("an earlier chapter is stale and must be regenerated first")
	errGenerationPreviousDerivedNotReady = errors.New("previous chapter derived data is not ready")
	errChapterTooLongToSplit             = errors.New("chapter is too long to split into chapters")
)

type generationPreviousChapterMissingError struct {
	NovelID      int
	MissingOrder int
}

func (e *generationPreviousChapterMissingError) Error() string {
	return fmt.Sprintf(
		"previous chapter %d is required before generating the next chapter for novel %d",
		e.MissingOrder,
		e.NovelID,
	)
}

func (e *generationPreviousChapterMissingError) Unwrap() error {
	return errGenerationPreviousChapterMissing
}

type generationNovelLock func(
	context.Context,
	int,
) error

type generationChapterLookup func(
	context.Context,
	int,
	int,
) (*ent.Chapter, error)

type generationPreviousChapterLookup func(
	context.Context,
	int,
	int,
) (*ent.Chapter, error)

func (s *entGenerationChapterStore) Prepare(
	ctx context.Context,
	novelID int,
	chapterID int,
	chapterIndex int,
) (*generationChapterTarget, error) {
	if novelID <= 0 {
		return nil, errors.New("invalid novel id")
	}
	if chapterID <= 0 && chapterIndex <= 0 {
		return nil, errors.New("invalid chapter index")
	}

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	txClient := tx.Client()
	if err := lockGenerationNovel(ctx, txClient, novelID); err != nil {
		return nil, err
	}
	query := txClient.Chapter.Query()
	if chapterID > 0 {
		query = query.Where(
			chapter.ID(chapterID),
			chapter.HasNovelWith(novel.ID(novelID)),
		)
	} else {
		query = query.Where(
			chapter.OrderEQ(chapterIndex),
			chapter.HasNovelWith(novel.ID(novelID)),
		)
	}

	row, err := query.Only(ctx)
	if ent.IsNotFound(err) {
		if err := tx.Rollback(); err != nil {
			return nil, err
		}
		committed = true
		if chapterID > 0 {
			return nil, errors.New("chapter not found")
		}
		return s.prepareNewGenerationChapter(ctx, novelID, chapterIndex)
	}
	if err != nil {
		return nil, err
	}
	if err := requireEarliestStaleTarget(ctx, txClient, novelID, row.Order); err != nil {
		return nil, err
	}
	target := generationChapterTargetFromRow(row)
	target.NovelID = novelID
	target.NovelUpdatedAt, err = generationNovelUpdatedAt(ctx, txClient, novelID)
	if err != nil {
		return nil, err
	}
	packet, err := preparePreviousContinuity(
		ctx,
		novelID,
		target.Order,
		func(ctx context.Context, novelID, order int) (*ent.Chapter, error) {
			return lookupPreviousChapterForShare(ctx, txClient, novelID, order)
		},
	)
	if err != nil {
		return nil, err
	}
	target.PreviousContinuity = packet
	if target.Order > 1 {
		previous, previousErr := lookupPreviousChapterForShare(ctx, txClient, novelID, target.Order-1)
		if previousErr == nil {
			target.PreviousChapterTail = lastRunes(previous.Content, maxPreviousChapterTailRunes)
		}
	}
	target.RecentChapterTexts = recentChapterContents(ctx, novelID, target.Order, func(ctx context.Context, novelID, order int) (*ent.Chapter, error) {
		return lookupPreviousChapterForShare(ctx, txClient, novelID, order)
	})
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	committed = true
	return target, nil
}

func (s *entGenerationChapterStore) prepareNewGenerationChapter(
	ctx context.Context,
	novelID int,
	chapterIndex int,
) (*generationChapterTarget, error) {
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	txClient := tx.Client()
	row, err := prepareNewGenerationChapter(
		ctx,
		novelID,
		chapterIndex,
		func(ctx context.Context, novelID int) error {
			if err := lockGenerationNovel(ctx, txClient, novelID); err != nil {
				return err
			}
			return requireEarliestStaleTarget(ctx, txClient, novelID, chapterIndex)
		},
		func(ctx context.Context, novelID, order int) (*ent.Chapter, error) {
			return lookupGenerationChapter(ctx, txClient, novelID, order)
		},
		func(ctx context.Context, novelID, order int) (*ent.Chapter, error) {
			return lookupPreviousChapterForShare(ctx, txClient, novelID, order)
		},
	)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, errors.New("generated chapter target is nil")
	}
	target := row
	target.NovelID = novelID
	target.NovelUpdatedAt, err = generationNovelUpdatedAt(ctx, txClient, novelID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	committed = true
	return target, nil
}

func prepareNewGenerationChapter(
	ctx context.Context,
	novelID int,
	chapterIndex int,
	lockNovel generationNovelLock,
	lookupTarget generationChapterLookup,
	lookup generationPreviousChapterLookup,
) (*generationChapterTarget, error) {
	if err := lockNovel(ctx, novelID); err != nil {
		return nil, err
	}
	row, err := lookupTarget(ctx, novelID, chapterIndex)
	if err == nil {
		target := generationChapterTargetFromRow(row)
		packet, err := preparePreviousContinuity(ctx, novelID, target.Order, lookup)
		if err != nil {
			return nil, err
		}
		target.PreviousContinuity = packet
		if target.Order > 1 {
			if previous, previousErr := lookup(ctx, novelID, target.Order-1); previousErr == nil {
				target.PreviousChapterTail = lastRunes(previous.Content, maxPreviousChapterTailRunes)
			}
		}
		target.RecentChapterTexts = recentChapterContents(ctx, novelID, target.Order, lookup)
		return target, nil
	}
	if !ent.IsNotFound(err) {
		return nil, err
	}
	packet, err := preparePreviousContinuity(
		ctx,
		novelID,
		chapterIndex,
		lookup,
	)
	if err != nil {
		return nil, err
	}
	row = &ent.Chapter{
		Order:         chapterIndex,
		Status:        "Draft",
		DerivedStatus: string(domain.DerivedStatusReady),
		OpenLoops:     []string{},
	}
	target := generationChapterTargetFromRow(row)
	target.PreviousContinuity = packet
	if target.Order > 1 {
		if previous, previousErr := lookup(ctx, novelID, target.Order-1); previousErr == nil {
			target.PreviousChapterTail = lastRunes(previous.Content, maxPreviousChapterTailRunes)
		}
	}
	target.RecentChapterTexts = recentChapterContents(ctx, novelID, target.Order, lookup)
	target.isNew = true
	return target, nil
}

func preparePreviousContinuity(
	ctx context.Context,
	novelID int,
	targetOrder int,
	lookup generationPreviousChapterLookup,
) (agents.ContinuityPacket, error) {
	if targetOrder <= 1 {
		return agents.ContinuityPacket{}, nil
	}
	previousOrder := targetOrder - 1
	previous, err := lookup(ctx, novelID, previousOrder)
	if ent.IsNotFound(err) {
		return agents.ContinuityPacket{}, &generationPreviousChapterMissingError{
			NovelID:      novelID,
			MissingOrder: previousOrder,
		}
	}
	if err != nil {
		return agents.ContinuityPacket{}, err
	}
	if previous.Status == string(domain.StatusStale) {
		return agents.ContinuityPacket{}, fmt.Errorf("%w: chapter %d", errGenerationEarlierChapterStale, previousOrder)
	}
	return continuityPacketFromChapter(previous), nil
}

func continuityPacketFromChapter(previous *ent.Chapter) agents.ContinuityPacket {
	if previous == nil {
		return agents.ContinuityPacket{}
	}
	packet := agents.ContinuityPacket{
		LastBeat:   strings.TrimSpace(previous.LastBeat),
		OpenLoops:  append([]string(nil), previous.OpenLoops...),
		NextAction: strings.TrimSpace(previous.NextAction),
	}
	if err := agents.ValidateContinuityPacket(&packet); err != nil {
		packet = agents.DeriveBatchContinuity(previous.Content)
	}
	return packet
}

func requireEarliestStaleTarget(
	ctx context.Context,
	client *ent.Client,
	novelID int,
	targetOrder int,
) error {
	if targetOrder <= 0 {
		return errors.New("invalid generation target order")
	}
	row, err := client.Chapter.Query().Where(
		chapter.StatusEQ(string(domain.StatusStale)),
		chapter.HasNovelWith(novel.ID(novelID)),
	).Order(chapter.ByOrder()).First(ctx)
	if ent.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if row.Order != targetOrder {
		return fmt.Errorf("%w: chapter %d", errGenerationEarlierChapterStale, row.Order)
	}
	return nil
}

func lockGenerationNovel(
	ctx context.Context,
	client *ent.Client,
	novelID int,
) error {
	_, err := client.Novel.Query().Where(
		novel.ID(novelID),
		func(selector *sql.Selector) {
			selector.ForUpdate()
		},
	).Only(ctx)
	return err
}

func lookupGenerationChapter(
	ctx context.Context,
	client *ent.Client,
	novelID int,
	order int,
) (*ent.Chapter, error) {
	return client.Chapter.Query().Where(
		chapter.OrderEQ(order),
		chapter.HasNovelWith(novel.ID(novelID)),
	).Only(ctx)
}

func lookupPreviousChapterForShare(
	ctx context.Context,
	client *ent.Client,
	novelID int,
	order int,
) (*ent.Chapter, error) {
	return client.Chapter.Query().Where(
		chapter.OrderEQ(order),
		chapter.HasNovelWith(novel.ID(novelID)),
		func(selector *sql.Selector) {
			selector.ForShare()
		},
	).Only(ctx)
}

func lookupPreviousChapter(
	ctx context.Context,
	client *ent.Client,
	novelID int,
	order int,
) (*ent.Chapter, error) {
	return lookupGenerationChapter(ctx, client, novelID, order)
}

func (s *entGenerationChapterStore) lookupPreviousChapter(
	ctx context.Context,
	novelID int,
	order int,
) (*ent.Chapter, error) {
	return lookupPreviousChapter(ctx, s.client, novelID, order)
}

func isChapterIntegrityConflict(err error) bool {
	return errors.Is(err, errGenerationPreviousChapterMissing) ||
		errors.Is(err, errGenerationPreviousDerivedNotReady) ||
		errors.Is(err, errGenerationEarlierChapterStale) ||
		errors.Is(err, errChapterOrderOccupied) ||
		errors.Is(err, errChapterHasSuccessor)
}

func chapterMutationHTTPStatus(err error) int {
	switch {
	case ent.IsNotFound(err):
		return http.StatusNotFound
	case isChapterIntegrityConflict(err):
		return http.StatusConflict
	default:
		return http.StatusInternalServerError
	}
}

func requireAvailableChapterOrder(
	ctx context.Context,
	novelID int,
	order int,
	currentChapterID int,
	lookup generationChapterLookup,
) error {
	row, err := lookup(ctx, novelID, order)
	if ent.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if currentChapterID > 0 && row.ID == currentChapterID {
		return nil
	}
	return errChapterOrderOccupied
}

func requirePreviousChapterOrder(
	ctx context.Context,
	novelID int,
	order int,
	currentChapterID int,
	lookup generationChapterLookup,
) error {
	if order <= 1 {
		return nil
	}
	previousOrder := order - 1
	row, err := lookup(ctx, novelID, previousOrder)
	if ent.IsNotFound(err) {
		return &generationPreviousChapterMissingError{
			NovelID:      novelID,
			MissingOrder: previousOrder,
		}
	}
	if err != nil {
		return err
	}
	if currentChapterID > 0 && row.ID == currentChapterID {
		return &generationPreviousChapterMissingError{
			NovelID:      novelID,
			MissingOrder: previousOrder,
		}
	}
	return nil
}

func chapterSuccessorResult(exists bool) error {
	if exists {
		return errChapterHasSuccessor
	}
	return nil
}

func requireNoChapterSuccessor(
	ctx context.Context,
	client *ent.Client,
	novelID int,
	order int,
) error {
	exists, err := client.Chapter.Query().Where(
		chapter.OrderGT(order),
		chapter.HasNovelWith(novel.ID(novelID)),
	).Exist(ctx)
	if err != nil {
		return err
	}
	return chapterSuccessorResult(exists)
}

func createChapterWithIntegrity(
	ctx context.Context,
	client *ent.Client,
	novelID int,
	requestedOrder int,
	title string,
	content string,
	status string,
) (*ent.Chapter, error) {
	tx, err := client.Tx(ctx)
	if err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	txClient := tx.Client()
	if err := lockGenerationNovel(ctx, txClient, novelID); err != nil {
		return nil, err
	}
	order := requestedOrder
	if order <= 0 {
		last, queryErr := txClient.Chapter.Query().Where(
			chapter.HasNovelWith(novel.ID(novelID)),
		).Order(ent.Desc(chapter.FieldOrder)).First(ctx)
		switch {
		case queryErr == nil:
			order = last.Order + 1
		case ent.IsNotFound(queryErr):
			order = 1
		default:
			return nil, queryErr
		}
	}
	lookup := func(ctx context.Context, novelID, order int) (*ent.Chapter, error) {
		return lookupGenerationChapter(ctx, txClient, novelID, order)
	}
	if err := requireAvailableChapterOrder(ctx, novelID, order, 0, lookup); err != nil {
		return nil, err
	}
	if err := requirePreviousChapterOrder(ctx, novelID, order, 0, lookup); err != nil {
		return nil, err
	}
	if title == "" {
		title = chapterTitle(order)
	}
	row, err := txClient.Chapter.Create().
		SetNovelID(novelID).
		SetTitle(title).
		SetContent(content).
		SetWordCount(wordCountOf(content)).
		SetOrder(order).
		SetStatus(status).
		Save(ctx)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	committed = true
	return row.Unwrap(), nil
}

func updateChapterMemoryMetadata(
	ctx context.Context,
	client *ent.Client,
	novelID int,
	chapterID int,
	mutate func(map[string]any),
) error {
	// 在库内按 JSONB 过滤，避免把整本小说的记忆条目读进内存再筛。
	rows, err := client.MemoryEntry.Query().Where(
		memoryentry.NovelID(strconv.Itoa(novelID)),
		memoryEntryChapterID(strconv.Itoa(chapterID)),
	).All(ctx)
	if err != nil {
		return err
	}
	for _, row := range rows {
		metadata := make(map[string]any, len(row.Metadata)+2)
		for key, value := range row.Metadata {
			metadata[key] = value
		}
		mutate(metadata)
		if err := client.MemoryEntry.UpdateOneID(row.ID).SetMetadata(metadata).Exec(ctx); err != nil {
			return err
		}
	}
	return nil
}

// memoryEntryChapterID 用 Postgres JSONB 操作符在库内匹配 metadata.chapter_id，
// 取代此前“整表拉取后逐行比较”的写法。
func memoryEntryChapterID(chapterID string) predicate.MemoryEntry {
	return predicate.MemoryEntry(func(selector *sql.Selector) {
		column := selector.C(memoryentry.FieldMetadata)
		selector.Where(sql.P(func(builder *sql.Builder) {
			builder.WriteString(fmt.Sprintf("%s->>'chapter_id' = ", column)).Arg(chapterID)
		}))
	})
}

func invalidateChapterDerivedData(
	ctx context.Context,
	client *ent.Client,
	novelID int,
	chapterIDs []int,
) error {
	if len(chapterIDs) == 0 {
		return nil
	}
	characterVersions, err := client.CharacterStateVersion.Query().Where(
		characterstateversion.ChapterIDIn(chapterIDs...),
		characterstateversion.Valid(true),
	).All(ctx)
	if err != nil {
		return err
	}
	characterIDs := make(map[int]struct{}, len(characterVersions))
	for _, version := range characterVersions {
		characterIDs[version.CharacterID] = struct{}{}
	}
	worldVersions, err := client.WorldStateVersion.Query().Where(
		worldstateversion.ChapterIDIn(chapterIDs...),
		worldstateversion.Valid(true),
	).All(ctx)
	if err != nil {
		return err
	}
	worldIDs := make(map[int]struct{}, len(worldVersions))
	for _, version := range worldVersions {
		worldIDs[version.WorldSettingID] = struct{}{}
	}
	relationshipVersions, err := client.RelationshipStateVersion.Query().Where(
		relationshipstateversion.ChapterIDIn(chapterIDs...),
		relationshipstateversion.Valid(true),
	).All(ctx)
	if err != nil {
		return err
	}
	if _, err := client.CharacterStateVersion.Update().Where(
		characterstateversion.ChapterIDIn(chapterIDs...),
	).SetValid(false).Save(ctx); err != nil {
		return err
	}
	if _, err := client.WorldStateVersion.Update().Where(
		worldstateversion.ChapterIDIn(chapterIDs...),
	).SetValid(false).Save(ctx); err != nil {
		return err
	}
	if _, err := client.RelationshipStateVersion.Update().Where(
		relationshipstateversion.ChapterIDIn(chapterIDs...),
	).SetValid(false).Save(ctx); err != nil {
		return err
	}
	for id := range characterIDs {
		latest, latestErr := client.CharacterStateVersion.Query().Where(
			characterstateversion.CharacterID(id), characterstateversion.Valid(true),
		).Order(characterstateversion.ByChapterIndex(sql.OrderDesc()), characterstateversion.ByID(sql.OrderDesc())).First(ctx)
		status := ""
		if latestErr == nil {
			status = latest.CurrentStatus
		} else if !ent.IsNotFound(latestErr) {
			return latestErr
		}
		if err := client.Character.UpdateOneID(id).SetCurrentStatus(status).SetStateVersioned(true).Exec(ctx); err != nil {
			return err
		}
	}
	for id := range worldIDs {
		latest, latestErr := client.WorldStateVersion.Query().Where(
			worldstateversion.WorldSettingID(id), worldstateversion.Valid(true),
		).Order(worldstateversion.ByChapterIndex(sql.OrderDesc()), worldstateversion.ByID(sql.OrderDesc())).First(ctx)
		state := ""
		if latestErr == nil {
			state = latest.CurrentState
		} else if !ent.IsNotFound(latestErr) {
			return latestErr
		}
		if err := client.WorldSetting.UpdateOneID(id).SetCurrentState(state).SetStateVersioned(true).Exec(ctx); err != nil {
			return err
		}
	}
	for _, version := range relationshipVersions {
		if err := databaseinfra.RebuildRelationshipCache(
			ctx, client, strconv.Itoa(novelID),
			version.SourceCharacterID, version.TargetCharacterID, version.RelationType,
		); err != nil {
			return err
		}
	}
	for _, chapterID := range chapterIDs {
		if err := updateChapterMemoryMetadata(ctx, client, novelID, chapterID, func(metadata map[string]any) {
			metadata["chapter_status"] = "Stale"
		}); err != nil {
			return err
		}
	}
	if err := rollbackChapterForeshadowResolutions(ctx, client, novelID, chapterIDs); err != nil {
		return err
	}
	return nil
}

// rollbackChapterForeshadowResolutions 撤销某章此前做出的伏笔回收标记。
// 章节正文被修改、重生成或删除后，该章曾判定“已回收”的伏笔不再可信：把回收来源指向这些章节的
// 伏笔恢复为 open，交由新的派生流程重新判定。
// 按 foreshadow_resolved_chapter_id（章节行 ID，精确且不受章节重排影响）匹配；
// 人工在设定集里手动标记的伏笔没有该字段，保持不变。
func rollbackChapterForeshadowResolutions(
	ctx context.Context,
	client *ent.Client,
	novelID int,
	chapterIDs []int,
) error {
	if len(chapterIDs) == 0 {
		return nil
	}
	chapterSet := make(map[string]struct{}, len(chapterIDs))
	for _, chapterID := range chapterIDs {
		chapterSet[strconv.Itoa(chapterID)] = struct{}{}
	}
	rows, err := client.MemoryEntry.Query().Where(
		memoryentry.NovelID(strconv.Itoa(novelID)),
		predicate.MemoryEntry(func(selector *sql.Selector) {
			selector.Where(sql.P(func(builder *sql.Builder) {
				builder.WriteString(fmt.Sprintf("%s->>'foreshadow_status' = ", selector.C(memoryentry.FieldMetadata))).Arg("resolved")
			}))
		}),
	).All(ctx)
	if err != nil {
		return fmt.Errorf("query resolved foreshadow memories: %w", err)
	}
	for _, row := range rows {
		chapterID, _ := row.Metadata["foreshadow_resolved_chapter_id"].(string)
		if _, affected := chapterSet[strings.TrimSpace(chapterID)]; !affected {
			continue
		}
		metadata := make(map[string]any, len(row.Metadata))
		for key, value := range row.Metadata {
			if key == "foreshadow_resolved_chapter" || key == "foreshadow_resolved_chapter_id" {
				continue
			}
			metadata[key] = value
		}
		metadata["foreshadow_status"] = "open"
		if err := client.MemoryEntry.UpdateOneID(row.ID).SetMetadata(metadata).Exec(ctx); err != nil {
			return fmt.Errorf("rollback foreshadow resolution: %w", err)
		}
	}
	return nil
}

func markFollowingChaptersStale(
	ctx context.Context,
	client *ent.Client,
	novelID int,
	chapterOrder int,
	excludeChapterID int,
) error {
	if novelID <= 0 || chapterOrder <= 0 {
		return errors.New("invalid chapter stale boundary")
	}
	staleRows, err := client.Chapter.Query().Where(
		chapter.IDNEQ(excludeChapterID),
		chapter.OrderGT(chapterOrder),
		chapter.HasNovelWith(novel.ID(novelID)),
	).Select(chapter.FieldID).Ints(ctx)
	if err != nil {
		return err
	}
	if _, err := client.Chapter.Update().Where(
		chapter.IDNEQ(excludeChapterID),
		chapter.OrderGT(chapterOrder),
		chapter.HasNovelWith(novel.ID(novelID)),
	).SetStatus(string(domain.StatusStale)).
		SetDerivedStatus(string(domain.DerivedStatusFailed)).
		SetDerivedGenerationID("").
		Save(ctx); err != nil {
		return err
	}
	if err := invalidateChapterDerivedData(ctx, client, novelID, staleRows); err != nil {
		return err
	}
	return nil
}

func updateChapterWithIntegrity(
	ctx context.Context,
	client *ent.Client,
	chapterID int,
	req UpdateChapterRequest,
) (*ent.Chapter, error) {
	tx, err := client.Tx(ctx)
	if err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	txClient := tx.Client()
	row, err := txClient.Chapter.Query().Where(chapter.ID(chapterID)).WithNovel().Only(ctx)
	if err != nil {
		return nil, err
	}
	novelRow, err := row.Edges.NovelOrErr()
	if err != nil {
		return nil, err
	}
	if err := lockGenerationNovel(ctx, txClient, novelRow.ID); err != nil {
		return nil, err
	}
	row, err = txClient.Chapter.Query().Where(
		chapter.ID(chapterID),
		chapter.HasNovelWith(novel.ID(novelRow.ID)),
	).Only(ctx)
	if err != nil {
		return nil, err
	}
	if req.Order != nil && *req.Order != row.Order {
		lookup := func(ctx context.Context, novelID, order int) (*ent.Chapter, error) {
			return lookupGenerationChapter(ctx, txClient, novelID, order)
		}
		if err := requireNoChapterSuccessor(ctx, txClient, novelRow.ID, row.Order); err != nil {
			return nil, err
		}
		if err := requireAvailableChapterOrder(ctx, novelRow.ID, *req.Order, chapterID, lookup); err != nil {
			return nil, err
		}
		if err := requirePreviousChapterOrder(ctx, novelRow.ID, *req.Order, chapterID, lookup); err != nil {
			return nil, err
		}
	}

	contentChanged := req.Content != nil && *req.Content != row.Content
	orderChanged := req.Order != nil && *req.Order != row.Order
	explicitStale := req.Status != nil && strings.TrimSpace(*req.Status) == string(domain.StatusStale) && row.Status != string(domain.StatusStale)
	targetInvalidated := contentChanged || orderChanged || explicitStale
	semanticChanged := targetInvalidated
	finalOrder := row.Order
	if orderChanged {
		semanticChanged = true
		finalOrder = *req.Order
	}
	staleBoundary := row.Order
	if finalOrder < staleBoundary {
		staleBoundary = finalOrder
	}
	update := txClient.Chapter.UpdateOneID(chapterID)
	if req.Title != nil {
		update.SetTitle(strings.TrimSpace(*req.Title))
	}
	if req.Order != nil {
		update.SetOrder(*req.Order)
		if orderChanged {
			update.SetStatus(string(domain.StatusStale)).
				SetLastBeat("").SetOpenLoops([]string{}).SetNextAction("")
		}
		if _, err := txClient.CharacterStateVersion.Update().
			Where(characterstateversion.ChapterID(chapterID)).
			SetChapterIndex(*req.Order).
			Save(ctx); err != nil {
			return nil, err
		}
		if _, err := txClient.WorldStateVersion.Update().
			Where(worldstateversion.ChapterID(chapterID)).
			SetChapterIndex(*req.Order).
			Save(ctx); err != nil {
			return nil, err
		}
		relationshipVersions, err := txClient.RelationshipStateVersion.Query().
			Where(relationshipstateversion.ChapterID(chapterID)).
			All(ctx)
		if err != nil {
			return nil, err
		}
		if _, err := txClient.RelationshipStateVersion.Update().
			Where(relationshipstateversion.ChapterID(chapterID)).
			SetChapterIndex(*req.Order).
			Save(ctx); err != nil {
			return nil, err
		}
		for _, version := range relationshipVersions {
			if err := databaseinfra.RebuildRelationshipCache(
				ctx, txClient, strconv.Itoa(novelRow.ID),
				version.SourceCharacterID, version.TargetCharacterID, version.RelationType,
			); err != nil {
				return nil, err
			}
		}
		if err := updateChapterMemoryMetadata(ctx, txClient, novelRow.ID, chapterID, func(metadata map[string]any) {
			metadata["chapter_index"] = *req.Order
		}); err != nil {
			return nil, err
		}
	}
	if req.Status != nil {
		requestedStatus := strings.TrimSpace(*req.Status)
		if row.Status == string(domain.StatusStale) && requestedStatus != string(domain.StatusStale) {
			return nil, errGenerationEarlierChapterStale
		}
		update.SetStatus(requestedStatus)
	}
	if req.Content != nil {
		update.SetContent(*req.Content)
		update.SetWordCount(wordCountOf(*req.Content))
		if contentChanged {
			update.SetStatus(string(domain.StatusStale)).
				SetLastBeat("").SetOpenLoops([]string{}).SetNextAction("")
		}
	}
	if targetInvalidated {
		update.SetStatus(string(domain.StatusStale)).
			SetDerivedStatus(string(domain.DerivedStatusFailed)).
			SetDerivedGenerationID("").
			SetLastBeat("").SetOpenLoops([]string{}).SetNextAction("")
	}
	row, err = update.Save(ctx)
	if err != nil {
		return nil, err
	}
	if semanticChanged {
		if targetInvalidated {
			if err := invalidateChapterDerivedData(ctx, txClient, novelRow.ID, []int{chapterID}); err != nil {
				return nil, err
			}
		}
		if err := markFollowingChaptersStale(ctx, txClient, novelRow.ID, staleBoundary, chapterID); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	committed = true
	return row.Unwrap(), nil
}

type deleteChapterOption func(*deleteChapterOptions)

type deleteChapterOptions struct {
	resequence bool
}

// WithChapterResequence 删除后把后续章节序号整体前移，并把受影响的后续章节标记为 stale。
func WithChapterResequence() deleteChapterOption {
	return func(options *deleteChapterOptions) {
		options.resequence = true
	}
}

func resequenceFollowingChapters(ctx context.Context, client *ent.Client, novelID int, deletedOrder int) error {
	rows, err := client.Chapter.Query().Where(
		chapter.OrderGT(deletedOrder),
		chapter.HasNovelWith(novel.ID(novelID)),
	).Order(ent.Asc(chapter.FieldOrder)).All(ctx)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if _, err := client.Chapter.UpdateOneID(row.ID).SetOrder(row.Order - 1).Save(ctx); err != nil {
			return err
		}
	}
	return nil
}

func deleteChapterWithIntegrity(
	ctx context.Context,
	client *ent.Client,
	chapterID int,
	opts ...deleteChapterOption,
) error {
	options := deleteChapterOptions{}
	for _, opt := range opts {
		opt(&options)
	}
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
	row, err := txClient.Chapter.Query().Where(chapter.ID(chapterID)).WithNovel().Only(ctx)
	if err != nil {
		return err
	}
	novelRow, err := row.Edges.NovelOrErr()
	if err != nil {
		return err
	}
	if err := lockGenerationNovel(ctx, txClient, novelRow.ID); err != nil {
		return err
	}
	row, err = txClient.Chapter.Query().Where(
		chapter.ID(chapterID),
		chapter.HasNovelWith(novel.ID(novelRow.ID)),
	).Only(ctx)
	if err != nil {
		return err
	}
	deletedOrder := row.Order
	if options.resequence {
		// 删除中间章时，先把后续章节整体标记为 stale（基于删除前的序号），随后再前移序号。
		if err := markFollowingChaptersStale(ctx, txClient, novelRow.ID, deletedOrder, chapterID); err != nil {
			return err
		}
	} else if err := requireNoChapterSuccessor(ctx, txClient, novelRow.ID, deletedOrder); err != nil {
		return err
	}
	characterVersions, err := txClient.CharacterStateVersion.Query().
		Where(characterstateversion.ChapterID(chapterID)).
		All(ctx)
	if err != nil {
		return err
	}
	characterIDs := make(map[int]struct{}, len(characterVersions))
	for _, version := range characterVersions {
		characterIDs[version.CharacterID] = struct{}{}
	}
	worldVersions, err := txClient.WorldStateVersion.Query().
		Where(worldstateversion.ChapterID(chapterID)).
		All(ctx)
	if err != nil {
		return err
	}
	worldIDs := make(map[int]struct{}, len(worldVersions))
	for _, version := range worldVersions {
		worldIDs[version.WorldSettingID] = struct{}{}
	}
	relationshipVersions, err := txClient.RelationshipStateVersion.Query().
		Where(relationshipstateversion.ChapterID(chapterID)).
		All(ctx)
	if err != nil {
		return err
	}
	type relationshipCacheKey struct {
		sourceID, targetID int
		relationType       string
	}
	relationshipKeys := make(map[relationshipCacheKey]struct{}, len(relationshipVersions))
	for _, version := range relationshipVersions {
		relationshipKeys[relationshipCacheKey{
			sourceID: version.SourceCharacterID, targetID: version.TargetCharacterID, relationType: version.RelationType,
		}] = struct{}{}
	}
	if _, err := txClient.CharacterStateVersion.Delete().Where(
		characterstateversion.ChapterID(chapterID),
	).Exec(ctx); err != nil {
		return err
	}
	if _, err := txClient.WorldStateVersion.Delete().Where(
		worldstateversion.ChapterID(chapterID),
	).Exec(ctx); err != nil {
		return err
	}
	if _, err := txClient.RelationshipStateVersion.Delete().Where(
		relationshipstateversion.ChapterID(chapterID),
	).Exec(ctx); err != nil {
		return err
	}
	if err := updateChapterMemoryMetadata(ctx, txClient, novelRow.ID, chapterID, func(metadata map[string]any) {
		metadata["chapter_status"] = "Stale"
	}); err != nil {
		return err
	}
	if err := rollbackChapterForeshadowResolutions(ctx, txClient, novelRow.ID, []int{chapterID}); err != nil {
		return err
	}
	if err := txClient.Chapter.DeleteOneID(chapterID).Exec(ctx); err != nil {
		return err
	}
	if options.resequence {
		if err := resequenceFollowingChapters(ctx, txClient, novelRow.ID, deletedOrder); err != nil {
			return err
		}
	}
	for id := range characterIDs {
		latest, latestErr := txClient.CharacterStateVersion.Query().
			Where(characterstateversion.CharacterID(id), characterstateversion.Valid(true)).
			Order(characterstateversion.ByChapterIndex(sql.OrderDesc()), characterstateversion.ByID(sql.OrderDesc())).
			First(ctx)
		status := ""
		if latestErr == nil {
			status = latest.CurrentStatus
		} else if !ent.IsNotFound(latestErr) {
			return latestErr
		}
		if err := txClient.Character.UpdateOneID(id).
			SetCurrentStatus(status).
			SetStateVersioned(true).
			Exec(ctx); err != nil {
			return err
		}
	}
	for id := range worldIDs {
		latest, latestErr := txClient.WorldStateVersion.Query().
			Where(worldstateversion.WorldSettingID(id), worldstateversion.Valid(true)).
			Order(worldstateversion.ByChapterIndex(sql.OrderDesc()), worldstateversion.ByID(sql.OrderDesc())).
			First(ctx)
		state := ""
		if latestErr == nil {
			state = latest.CurrentState
		} else if !ent.IsNotFound(latestErr) {
			return latestErr
		}
		if err := txClient.WorldSetting.UpdateOneID(id).
			SetCurrentState(state).
			SetStateVersioned(true).
			Exec(ctx); err != nil {
			return err
		}
	}
	for key := range relationshipKeys {
		if err := databaseinfra.RebuildRelationshipCache(
			ctx,
			txClient,
			strconv.Itoa(novelRow.ID),
			key.sourceID,
			key.targetID,
			key.relationType,
		); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	return nil
}

func (s *entGenerationChapterStore) Save(
	ctx context.Context,
	target *generationChapterTarget,
	state *agents.GenerationState,
) (int, error) {
	if err := validateGenerationChapterSave(target, state); err != nil {
		return 0, err
	}
	if target.NovelID <= 0 || target.NovelUpdatedAt.IsZero() {
		return 0, errGenerationChapterChanged
	}

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return 0, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	txClient := tx.Client()
	if err := lockGenerationNovel(ctx, txClient, target.NovelID); err != nil {
		if ent.IsNotFound(err) {
			return 0, errGenerationChapterChanged
		}
		return 0, err
	}
	novelUpdatedAt, err := generationNovelUpdatedAt(ctx, txClient, target.NovelID)
	if err != nil {
		if ent.IsNotFound(err) {
			return 0, errGenerationChapterChanged
		}
		return 0, err
	}
	if err := validateGenerationNovelSource(target.NovelUpdatedAt, novelUpdatedAt); err != nil {
		return 0, err
	}

	if target.isNew {
		if err := requireAvailableChapterOrder(ctx, target.NovelID, target.Order, 0, func(ctx context.Context, novelID, order int) (*ent.Chapter, error) {
			return lookupGenerationChapter(ctx, txClient, novelID, order)
		}); err != nil {
			return 0, err
		}
		if err := requireEarliestStaleTarget(ctx, txClient, target.NovelID, target.Order); err != nil {
			return 0, err
		}
		if target.Order > 1 {
			previous, previousErr := lookupPreviousChapter(ctx, txClient, target.NovelID, target.Order-1)
			if previousErr != nil {
				return 0, previousErr
			}
			if previous.Status == string(domain.StatusStale) {
				return 0, errGenerationEarlierChapterStale
			}
			currentPacket := continuityPacketFromChapter(previous)
			if err := agents.ValidateContinuityPacket(&currentPacket); err != nil {
				if !target.PreviousContinuity.IsEmpty() {
					return 0, errGenerationChapterChanged
				}
			} else if !continuityPacketsEqual(target.PreviousContinuity, currentPacket) {
				return 0, errGenerationChapterChanged
			}
		}
		chapterTitleValue := target.Title
		if strings.TrimSpace(chapterTitleValue) == "" {
			chapterTitleValue = chapterTitle(target.Order)
		}
		// 新章节：模型拟定的短标题优先于默认“第N章”（target.Title 为空时）。
		if generatedTitle := generatedChapterTitle(state, target.Order, chapterTitleValue); generatedTitle != "" {
			chapterTitleValue = generatedTitle
		}
		row, createErr := txClient.Chapter.Create().
			SetNovelID(target.NovelID).
			SetTitle(chapterTitleValue).
			SetContent(state.Draft).
			SetWordCount(wordCountOf(state.Draft)).
			SetOrder(target.Order).
			SetStatus("Draft").
			SetDerivedStatus(string(domain.DerivedStatusPending)).
			SetDerivedGenerationID(state.GenerationID).
			SetLastBeat(state.Continuity.LastBeat).
			SetOpenLoops(state.Continuity.OpenLoops).
			SetNextAction(state.Continuity.NextAction).
			Save(ctx)
		if createErr != nil {
			return 0, createErr
		}
		if err := databaseinfra.InitializeDerivedTasks(ctx, txClient, row.ID, state.GenerationID, domain.DerivedTaskPending); err != nil {
			return 0, err
		}
		if !target.skipFollowingStale {
			if err := markFollowingChaptersStale(ctx, txClient, target.NovelID, target.Order, row.ID); err != nil {
				return 0, err
			}
		}
		if err := tx.Commit(); err != nil {
			return 0, err
		}
		committed = true
		return row.ID, nil
	}

	update := txClient.Chapter.
		UpdateOneID(target.ID).
		Where(
			// 仅以更新时间和序号判定“用户是否在生成期间改过这一章”；
			// open_loops/派生字段等系统字段由派生流程异步维护，不参与乐观锁，
			// 否则 stale 章重新生成等场景会误报 chapter_changed。
			chapter.OrderEQ(target.Order),
			chapter.UpdatedAtEQ(target.UpdatedAt),
		).
		SetContent(state.Draft).
		SetWordCount(wordCountOf(state.Draft)).
		SetStatus("Draft").
		SetDerivedStatus(string(domain.DerivedStatusPending)).
		SetDerivedGenerationID(state.GenerationID).
		SetLastBeat(state.Continuity.LastBeat).
		SetOpenLoops(state.Continuity.OpenLoops).
		SetNextAction(state.Continuity.NextAction)
	// 已有章节重新生成：仅当现有标题仍是默认占位（空或“第N章”）时才采用模型短标题，
	// 不覆盖用户手工改过的标题。
	if generatedTitle := generatedChapterTitle(state, target.Order, target.Title); generatedTitle != "" {
		update.SetTitle(generatedTitle)
	}
	_, err = update.Save(ctx)
	if ent.IsNotFound(err) {
		if current, qErr := txClient.Chapter.Get(ctx, target.ID); qErr == nil {
			log.Printf("[Generation] chapter_changed chapter_id=%d order %d->%d updated_at %v->%v",
				target.ID, target.Order, current.Order, target.UpdatedAt, current.UpdatedAt)
		}
		return 0, errGenerationChapterChanged
	}
	if err != nil {
		return 0, err
	}
	if err := databaseinfra.InitializeDerivedTasks(
		ctx,
		txClient,
		target.ID,
		state.GenerationID,
		domain.DerivedTaskPending,
	); err != nil {
		return 0, err
	}
	if err := invalidateChapterDerivedData(ctx, txClient, target.NovelID, []int{target.ID}); err != nil {
		return 0, err
	}
	if !target.skipFollowingStale {
		if err := markFollowingChaptersStale(ctx, txClient, target.NovelID, target.Order, target.ID); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	committed = true
	return target.ID, nil
}

func continuityPacketsEqual(left, right agents.ContinuityPacket) bool {
	if left.LastBeat != right.LastBeat || left.NextAction != right.NextAction || len(left.OpenLoops) != len(right.OpenLoops) {
		return false
	}
	for index := range left.OpenLoops {
		if left.OpenLoops[index] != right.OpenLoops[index] {
			return false
		}
	}
	return true
}

// generatedChapterTitle 返回本次生成可采用的模型短标题；仅当现有标题为空或仍是默认占位“第N章”时采用，
// 不覆盖用户手工改过的标题。没有生成标题或不应覆盖时返回空串。
func generatedChapterTitle(state *agents.GenerationState, order int, currentTitle string) string {
	if state == nil {
		return ""
	}
	title := strings.TrimSpace(state.Continuity.Title)
	if title == "" {
		return ""
	}
	existing := strings.TrimSpace(currentTitle)
	if existing == "" || existing == chapterTitle(order) {
		return title
	}
	return ""
}

// splitDerivedChapterState 为拆章后保存的每一章构造派生处理状态。
// 每章必须使用自己的序号和分段正文：ChapterIndex 为 0 会让角色/世界观派生校验失败，
// 使用整篇正文则会把整篇重复摘要进每一章的记忆。
func splitDerivedChapterState(
	novelID string,
	generationID string,
	chapterID int,
	chapterOrder int,
	draft string,
) *agents.GenerationState {
	return &agents.GenerationState{
		GenerationID:               generationID,
		NovelID:                    novelID,
		ChapterID:                  strconv.Itoa(chapterID),
		ChapterIndex:               chapterOrder,
		Draft:                      draft,
		ContinuityExtractionFailed: true,
	}
}

// saveSplitChapters 将超长草稿拆成多章落库，同时返回与 chapterIDs 一一对应的分段正文，
// 供后续逐章派生处理使用。
func saveSplitChapters(
	ctx context.Context,
	store generationChapterStore,
	target *generationChapterTarget,
	state *agents.GenerationState,
	generationID string,
	splitCount int,
) ([]int, []string, error) {
	eventStore, ok := store.(eventGenerationChapterStore)
	if !ok {
		return nil, nil, errors.New("chapter store does not support multi-chapter persistence")
	}
	if target == nil || state == nil {
		return nil, nil, errors.New("split chapter save requires target and state")
	}
	segments, splitErr := agents.SplitEventDraft(state.Draft, splitCount)
	if splitErr != nil {
		return nil, nil, fmt.Errorf("%w: %v", errChapterTooLongToSplit, splitErr)
	}
	if len(segments) != splitCount {
		return nil, nil, fmt.Errorf("split chapter produced %d segments, expected %d", len(segments), splitCount)
	}
	targets, buildErr := buildSplitTargets(target, splitCount)
	if buildErr != nil {
		return nil, nil, buildErr
	}
	ids, saveErr := eventStore.SaveEvent(ctx, targets, generationID, segments)
	if saveErr != nil {
		return nil, nil, saveErr
	}
	return ids, segments, nil
}

func buildSplitTargets(base *generationChapterTarget, count int) ([]*generationChapterTarget, error) {
	if base == nil {
		return nil, errors.New("split target base is nil")
	}
	if count < 2 || count > agents.MaxSplitChapters {
		return nil, fmt.Errorf("split chapter count must be between 2 and %d", agents.MaxSplitChapters)
	}
	targets := make([]*generationChapterTarget, 0, count)
	targets = append(targets, base)
	for index := 1; index < count; index++ {
		targets = append(targets, &generationChapterTarget{
			ID:             0,
			NovelID:        base.NovelID,
			Order:          base.Order + index,
			NovelUpdatedAt: base.NovelUpdatedAt,
			isNew:          true,
		})
	}
	return targets, nil
}

func validateGenerationChapterSave(
	target *generationChapterTarget,
	state *agents.GenerationState,
) error {
	if target == nil {
		return errors.New("generation chapter target is nil")
	}
	if state == nil {
		return errors.New("generation state is nil")
	}
	if !state.IsApproved && !state.SaveEligible {
		return errors.New("generation state is not approved")
	}
	if state.SaveEligible && agents.HasBlockingGeneratedContentIssues(state.Draft) {
		return errors.New("generated chapter content contains blocking validation issues")
	}
	if !state.SaveEligible {
		issues := agents.ValidateGeneratedContent(state.Draft)
		if len(issues) > 0 {
			codes := make([]string, 0, len(issues))
			for _, issue := range issues {
				codes = append(codes, issue.Code)
			}
			return fmt.Errorf(
				"generated chapter content failed validation: %s",
				strings.Join(codes, ", "),
			)
		}
	}
	if !state.ContinuityExtractionFailed {
		if err := agents.ValidateContinuityPacketAgainstDraft(&state.Continuity, state.Draft); err != nil {
			return fmt.Errorf("generated chapter continuity failed validation: %w", err)
		}
	}
	return nil
}

func generationNovelSourceMatches(expected, actual time.Time) bool {
	return !expected.IsZero() && expected.Equal(actual)
}

func validateGenerationNovelSource(expected, actual time.Time) error {
	if !generationNovelSourceMatches(expected, actual) {
		return errGenerationChapterChanged
	}
	return nil
}

func generationNovelUpdatedAt(
	ctx context.Context,
	client *ent.Client,
	novelID int,
) (time.Time, error) {
	row, err := client.Novel.Query().Where(novel.ID(novelID)).Only(ctx)
	if err != nil {
		return time.Time{}, err
	}
	return row.UpdatedAt, nil
}

func generationChapterTargetFromRow(row *ent.Chapter) *generationChapterTarget {
	return &generationChapterTarget{
		ID:                  row.ID,
		Title:               row.Title,
		Content:             row.Content,
		WordCount:           row.WordCount,
		Order:               row.Order,
		Status:              row.Status,
		DerivedStatus:       row.DerivedStatus,
		DerivedGenerationID: row.DerivedGenerationID,
		LastBeat:            row.LastBeat,
		OpenLoops:           append([]string(nil), row.OpenLoops...),
		NextAction:          row.NextAction,
		UpdatedAt:           row.UpdatedAt,
	}
}
