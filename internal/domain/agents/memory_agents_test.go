package agents

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	domain "github.com/ai-novel/studio/internal/domain/novel"
)

type memoryAgentTestLLM struct {
	response string
}

func (f memoryAgentTestLLM) Generate(context.Context, string, string) (string, error) {
	return f.response, nil
}

func (f memoryAgentTestLLM) StreamGenerate(
	context.Context,
	string,
	string,
	func(string) error,
) error {
	return nil
}

type characterRepositoryFake struct {
	listErr                 error
	saveCharacterErr        error
	saveRelationErr         error
	existing                *domain.Character
	byName                  map[string]*domain.Character
	relationships           []*domain.Relationship
	savedCharacter          *domain.Character
	savedRef                domain.ChapterStateRef
	saveCharacterCalls      int
	lastCharacterName       string
	listBeforeIndex         int
	savedRelationship       *domain.Relationship
	savedChanges            []domain.RelationshipChange
	relationshipBeforeIndex int
}

func (*characterRepositoryFake) GetCharacter(context.Context, string) (*domain.Character, error) {
	return nil, errors.New("not found")
}

func (r *characterRepositoryFake) FindByName(_ context.Context, _ string, name string) (*domain.Character, error) {
	if character := r.byName[name]; character != nil {
		copy := *character
		return &copy, nil
	}
	if r.existing == nil {
		return nil, errors.New("not found")
	}
	copy := *r.existing
	return &copy, nil
}

func (r *characterRepositoryFake) ListCharacters(context.Context, string) ([]*domain.Character, error) {
	if r.listErr != nil {
		return nil, r.listErr
	}
	if r.existing == nil {
		return nil, nil
	}
	return []*domain.Character{r.existing}, nil
}

func (r *characterRepositoryFake) ListCharactersBeforeChapter(
	ctx context.Context,
	novelID string,
	chapterIndex int,
) ([]*domain.Character, error) {
	r.listBeforeIndex = chapterIndex
	return r.ListCharacters(ctx, novelID)
}

func (r *characterRepositoryFake) ReplaceChapterCharacters(
	_ context.Context,
	ref domain.ChapterStateRef,
	characters []*domain.Character,
) ([]*domain.Character, error) {
	if r.saveCharacterErr != nil {
		return nil, r.saveCharacterErr
	}
	r.saveCharacterCalls++
	r.savedRef = ref
	result := make([]*domain.Character, len(characters))
	for index, input := range characters {
		canonical := *input
		canonical.ID = fmt.Sprintf("%d", index+1)
		canonical.NovelID = ref.NovelID
		if r.existing != nil && r.existing.Name == input.Name {
			canonical.ID = "1"
			canonical.NovelID = r.existing.NovelID
			if strings.TrimSpace(r.existing.Gender) != "" {
				canonical.Gender = r.existing.Gender
			}
			if r.existing.Age != 0 {
				canonical.Age = r.existing.Age
			}
			if strings.TrimSpace(r.existing.Appearance) != "" {
				canonical.Appearance = r.existing.Appearance
			}
			if strings.TrimSpace(r.existing.Personality) != "" {
				canonical.Personality = r.existing.Personality
			}
			if strings.TrimSpace(r.existing.Background) != "" {
				canonical.Background = r.existing.Background
			}
		}
		copy := canonical
		result[index] = &copy
		if index == 0 {
			r.savedCharacter = &copy
		}
	}
	return result, nil
}

func (r *characterRepositoryFake) ReplaceChapterRelationships(
	_ context.Context,
	_ domain.ChapterStateRef,
	changes []domain.RelationshipChange,
) ([]*domain.Relationship, error) {
	r.savedChanges = append([]domain.RelationshipChange(nil), changes...)
	if r.saveRelationErr != nil {
		return nil, r.saveRelationErr
	}
	result := make([]*domain.Relationship, 0, len(changes))
	for _, change := range changes {
		if change.Operation == domain.RelationshipOperationRemove {
			continue
		}
		relationship := &domain.Relationship{
			ID:              "1",
			SourceCharacter: change.SourceCharacter,
			TargetCharacter: change.TargetCharacter,
			RelationType:    change.RelationType,
			Description:     change.Description,
		}
		result = append(result, relationship)
		copy := *relationship
		r.savedRelationship = &copy
	}
	return result, nil
}

func (r *characterRepositoryFake) ListRelationshipsBeforeChapter(
	_ context.Context,
	_ string,
	chapterIndex int,
) ([]*domain.Relationship, error) {
	r.relationshipBeforeIndex = chapterIndex
	return r.relationships, nil
}

func (r *characterRepositoryFake) ListRelationships(context.Context, string) ([]*domain.Relationship, error) {
	return r.relationships, nil
}

type worldRepositoryFake struct {
	listErr         error
	saveErr         error
	existing        *domain.WorldSetting
	savedSetting    *domain.WorldSetting
	savedRef        domain.ChapterStateRef
	saveCalls       int
	listBeforeIndex int
}

func (r *worldRepositoryFake) FindByName(context.Context, string, string) (*domain.WorldSetting, error) {
	if r.existing == nil {
		return nil, errors.New("not found")
	}
	copy := *r.existing
	return &copy, nil
}

func (*worldRepositoryFake) ListByCategory(context.Context, string, string) ([]*domain.WorldSetting, error) {
	return nil, nil
}

func (r *worldRepositoryFake) ListAll(context.Context, string) ([]*domain.WorldSetting, error) {
	if r.listErr != nil {
		return nil, r.listErr
	}
	if r.existing == nil {
		return nil, nil
	}
	return []*domain.WorldSetting{r.existing}, nil
}

func (r *worldRepositoryFake) ListWorldSettingsBeforeChapter(
	ctx context.Context,
	novelID string,
	chapterIndex int,
) ([]*domain.WorldSetting, error) {
	r.listBeforeIndex = chapterIndex
	return r.ListAll(ctx, novelID)
}

func (r *worldRepositoryFake) ReplaceChapterWorldSettings(
	_ context.Context,
	ref domain.ChapterStateRef,
	settings []*domain.WorldSetting,
) ([]*domain.WorldSetting, error) {
	if r.saveErr != nil {
		return nil, r.saveErr
	}
	r.saveCalls++
	r.savedRef = ref
	result := make([]*domain.WorldSetting, len(settings))
	for index, input := range settings {
		canonical := *input
		canonical.ID = fmt.Sprintf("%d", index+1)
		canonical.NovelID = ref.NovelID
		if r.existing != nil && r.existing.Name == input.Name {
			canonical.ID = "1"
			canonical.NovelID = r.existing.NovelID
			if strings.TrimSpace(r.existing.Category) != "" {
				canonical.Category = r.existing.Category
			}
			if strings.TrimSpace(r.existing.Description) != "" {
				canonical.Description = r.existing.Description
			}
		}
		copy := canonical
		result[index] = &copy
		if index == 0 {
			r.savedSetting = &copy
		}
	}
	return result, nil
}

func characterEvidenceDraft() string {
	return "青云山 地理 终年云雾环绕的修炼宗门 本章结束时山门封闭并由长老守卫 本章结束时山门封闭 玄天镜 宝物 可映照灵力轨迹的古镜 本章结束时由林云持有 群山中的修炼宗门 山门已经封闭 林云 男 20 黑衣 谨慎 边城出身 旧外貌 新外貌 新性格 新背景 坚定 旧背景 留在青云山等待消息 寻找苏青 苏青 与林云会合 本章结束时已进入密室 本章结束时离开边城"
}

func TestCharacterAgentReturnsRepositoryErrors(t *testing.T) {
	listErr := errors.New("list failed")
	agent := NewCharacterAgent(memoryAgentTestLLM{}, &characterRepositoryFake{listErr: listErr})
	if _, err := agent.Run(context.Background(), &GenerationState{GenerationID: "generation", NovelID: "7", ChapterID: "11", ChapterIndex: 4, Draft: characterEvidenceDraft()}); !errors.Is(err, listErr) {
		t.Fatalf("list error = %v, want %v", err, listErr)
	}

	saveErr := errors.New("save character failed")
	agent = NewCharacterAgent(memoryAgentTestLLM{response: `{"characters":[{"name":"林云","current_status":"留在青云山等待消息","identity_evidence":"林云","state_evidence":"留在青云山等待消息"}]}`}, &characterRepositoryFake{saveCharacterErr: saveErr})
	if _, err := agent.Run(context.Background(), &GenerationState{GenerationID: "generation", NovelID: "7", ChapterID: "11", ChapterIndex: 4, Draft: characterEvidenceDraft()}); !errors.Is(err, saveErr) {
		t.Fatalf("save character error = %v, want %v", err, saveErr)
	}

	relationErr := errors.New("save relationship failed")
	relationRepo := &characterRepositoryFake{saveRelationErr: relationErr}
	agent = NewCharacterAgent(memoryAgentTestLLM{response: `{"characters":[{"name":"林云","current_status":"寻找苏青","identity_evidence":"林云","state_evidence":"寻找苏青"},{"name":"苏青","current_status":"与林云会合","identity_evidence":"苏青","state_evidence":"与林云会合"}],"relationships":[{"source":"林云","target":"苏青","relation_type":"盟友","evidence":"与林云会合"}]}`}, relationRepo)
	if _, err := agent.Run(context.Background(), &GenerationState{GenerationID: "generation", NovelID: "7", ChapterID: "11", ChapterIndex: 4, Draft: characterEvidenceDraft()}); !errors.Is(err, relationErr) {
		t.Fatalf("save relationship error = %v, want %v", err, relationErr)
	}
	if relationRepo.saveCharacterCalls != 1 || relationRepo.savedCharacter == nil {
		t.Fatalf("character state replacement was not committed before relationship failure: calls=%d character=%#v", relationRepo.saveCharacterCalls, relationRepo.savedCharacter)
	}
}

func TestCharacterAgentUsesCanonicalRelationshipEndpoints(t *testing.T) {
	repo := &characterRepositoryFake{}
	llm := memoryAgentTestLLM{response: `{"characters":[{"name":"林云","current_status":"寻找苏青","identity_evidence":"林云","state_evidence":"寻找苏青"},{"name":"苏青","current_status":"与林云会合","identity_evidence":"苏青","state_evidence":"与林云会合"}],"relationships":[{"source":"林云","target":"苏青","relation_type":"盟友","evidence":"与林云会合"}]}`}
	state := &GenerationState{GenerationID: "generation", NovelID: "7", ChapterID: "11", ChapterIndex: 4, Draft: characterEvidenceDraft()}

	if _, err := NewCharacterAgent(llm, repo).Run(context.Background(), state); err != nil {
		t.Fatal(err)
	}
	if repo.savedRelationship == nil || repo.savedRelationship.SourceCharacter.ID != "1" || repo.savedRelationship.TargetCharacter.ID != "2" {
		t.Fatalf("relationship = %#v", repo.savedRelationship)
	}
	if len(repo.savedChanges) != 1 || repo.savedChanges[0].Operation != domain.RelationshipOperationUpsert {
		t.Fatalf("relationship changes = %#v", repo.savedChanges)
	}
}

func TestCharacterAgentReturnsRelationshipResolutionError(t *testing.T) {
	repo := &characterRepositoryFake{}
	llm := memoryAgentTestLLM{response: `{"characters":[],"relationships":[{"source":"林云","target":"苏青","relation_type":"盟友","evidence":"与林云会合"}]}`}
	state := &GenerationState{GenerationID: "generation", NovelID: "7", ChapterID: "11", ChapterIndex: 4, Draft: characterEvidenceDraft()}

	if _, err := NewCharacterAgent(llm, repo).Run(context.Background(), state); err == nil || !strings.Contains(err.Error(), "resolve relationship character") {
		t.Fatalf("error = %v", err)
	}
	if repo.saveCharacterCalls != 0 {
		t.Fatalf("character states committed before relationship resolution: %d", repo.saveCharacterCalls)
	}
}

func TestCharacterAgentPreservesStaticLedgerAndReplacesCurrentStatus(t *testing.T) {
	repo := &characterRepositoryFake{existing: &domain.Character{
		NovelID:       "7",
		Name:          "林云",
		Gender:        "男",
		Age:           20,
		Appearance:    "旧外貌",
		Personality:   "坚定",
		Background:    "旧背景",
		CurrentStatus: "上一章状态",
	}}
	llm := memoryAgentTestLLM{response: `{"characters":[{"name":"林云","gender":"女","age":30,"appearance":"新外貌","personality":"新性格","background":"新背景","current_status":"本章结束时已进入密室","identity_evidence":"林云","state_evidence":"本章结束时已进入密室"}]}`}

	if _, err := NewCharacterAgent(llm, repo).Run(context.Background(), &GenerationState{GenerationID: "generation", NovelID: "7", ChapterID: "11", ChapterIndex: 4, Draft: characterEvidenceDraft()}); err != nil {
		t.Fatal(err)
	}
	if repo.savedCharacter == nil {
		t.Fatal("character was not saved")
	}
	got := repo.savedCharacter
	if got.Gender != "男" || got.Age != 20 || got.Appearance != "旧外貌" || got.Personality != "坚定" || got.Background != "旧背景" {
		t.Fatalf("static fields were overwritten: %#v", got)
	}
	if got.CurrentStatus != "本章结束时已进入密室" {
		t.Fatalf("CurrentStatus = %q", got.CurrentStatus)
	}
	if repo.listBeforeIndex != 4 || repo.savedRef.ChapterID != "11" || repo.savedRef.ChapterIndex != 4 || repo.savedRef.GenerationID != "generation" {
		t.Fatalf("chapter state boundary/ref = %d / %#v", repo.listBeforeIndex, repo.savedRef)
	}
}

func TestCharacterAgentFillsMissingStaticFields(t *testing.T) {
	repo := &characterRepositoryFake{existing: &domain.Character{
		NovelID:       "7",
		Name:          "林云",
		Gender:        "   ",
		Appearance:    "   ",
		Personality:   "   ",
		Background:    "   ",
		CurrentStatus: "上一章状态",
	}}
	llm := memoryAgentTestLLM{response: `{"characters":[{"name":"林云","gender":"男","age":20,"appearance":"黑衣","personality":"谨慎","background":"边城出身","current_status":"本章结束时离开边城","identity_evidence":"林云","static_evidence":"男 20 黑衣 谨慎 边城出身","state_evidence":"本章结束时离开边城"}]}`}

	if _, err := NewCharacterAgent(llm, repo).Run(context.Background(), &GenerationState{GenerationID: "generation", NovelID: "7", ChapterID: "11", ChapterIndex: 4, Draft: characterEvidenceDraft()}); err != nil {
		t.Fatal(err)
	}
	got := repo.savedCharacter
	if got == nil || got.Gender != "男" || got.Age != 20 || got.Appearance != "黑衣" || got.Personality != "谨慎" || got.Background != "边城出身" {
		t.Fatalf("missing static fields were not filled: %#v", got)
	}
	if got.CurrentStatus != "本章结束时离开边城" {
		t.Fatalf("CurrentStatus = %q", got.CurrentStatus)
	}
}

func TestWorldAgentPromptExtractsInsteadOfSelfRejecting(t *testing.T) {
	repo := &worldRepositoryFake{}
	llm := &queuedStructuredLLM{responses: []string{"[]"}}
	_, err := NewWorldAgent(llm, repo).Run(context.Background(), &GenerationState{
		GenerationID: "generation", NovelID: "7", ChapterID: "11", ChapterIndex: 4, Draft: "林云在城门等待",
	})
	if err != nil {
		t.Fatal(err)
	}
	// 精简后的 prompt 应保留硬约束（字段、逐字证据、JSON），
	// 同时不再包含会让非推理模型过度保守、直接返回 [] 的“必须空数组/直接省略”指令。
	for _, rule := range []string{"当前状态", "原文依据", "逐字", "JSON"} {
		if !strings.Contains(llm.systems[0], rule) {
			t.Fatalf("world prompt missing %q", rule)
		}
	}
	for _, forbidden := range []string{"必须严格输出空数组", "不要输出该设定", "直接省略该更新"} {
		if strings.Contains(llm.systems[0], forbidden) {
			t.Fatalf("world prompt still contains self-rejecting rule %q", forbidden)
		}
	}
}

func TestWorldAgentPreservesStaticLedgerAndReplacesCurrentState(t *testing.T) {
	repo := &worldRepositoryFake{existing: &domain.WorldSetting{
		NovelID:      "7",
		Category:     "地理",
		Name:         "青云山",
		Description:  "终年云雾环绕的修炼宗门",
		CurrentState: "山门开放",
	}}
	llm := memoryAgentTestLLM{response: `[{"category":"势力","name":"青云山","description":"被改写的说明","current_state":"本章结束时山门封闭并由长老守卫","identity_evidence":"青云山","state_evidence":"本章结束时山门封闭并由长老守卫"}]`}

	if _, err := NewWorldAgent(llm, repo).Run(context.Background(), &GenerationState{GenerationID: "generation", NovelID: "7", ChapterID: "11", ChapterIndex: 4, Draft: characterEvidenceDraft()}); err != nil {
		t.Fatal(err)
	}
	got := repo.savedSetting
	if got == nil {
		t.Fatal("world setting was not saved")
	}
	if got.Category != "地理" || got.Description != "终年云雾环绕的修炼宗门" {
		t.Fatalf("static fields were overwritten: %#v", got)
	}
	if got.CurrentState != "本章结束时山门封闭并由长老守卫" {
		t.Fatalf("CurrentState = %q", got.CurrentState)
	}
	if repo.listBeforeIndex != 4 || repo.savedRef.ChapterID != "11" || repo.savedRef.ChapterIndex != 4 || repo.savedRef.GenerationID != "generation" {
		t.Fatalf("chapter state boundary/ref = %d / %#v", repo.listBeforeIndex, repo.savedRef)
	}
}

func TestWorldAgentFillsMissingStaticFields(t *testing.T) {
	repo := &worldRepositoryFake{existing: &domain.WorldSetting{
		NovelID:      "7",
		Category:     "   ",
		Name:         "青云山",
		Description:  "   ",
		CurrentState: "旧状态",
	}}
	llm := memoryAgentTestLLM{response: `[{"category":"地理","name":"青云山","description":"终年云雾环绕的修炼宗门","current_state":"本章结束时山门封闭","identity_evidence":"青云山","static_evidence":"地理 终年云雾环绕的修炼宗门","state_evidence":"本章结束时山门封闭"}]`}

	if _, err := NewWorldAgent(llm, repo).Run(context.Background(), &GenerationState{GenerationID: "generation", NovelID: "7", ChapterID: "11", ChapterIndex: 4, Draft: characterEvidenceDraft()}); err != nil {
		t.Fatal(err)
	}
	got := repo.savedSetting
	if got == nil || got.Category != "地理" || got.Description != "终年云雾环绕的修炼宗门" {
		t.Fatalf("missing static fields were not filled: %#v", got)
	}
	if got.CurrentState != "本章结束时山门封闭" {
		t.Fatalf("CurrentState = %q", got.CurrentState)
	}
}

func TestWorldAgentCreatesCompleteLedgerEntry(t *testing.T) {
	repo := &worldRepositoryFake{}
	llm := memoryAgentTestLLM{response: `[{"category":"宝物","name":"玄天镜","description":"可映照灵力轨迹的古镜","current_state":"本章结束时由林云持有","identity_evidence":"玄天镜","static_evidence":"宝物 可映照灵力轨迹的古镜","state_evidence":"本章结束时由林云持有"}]`}

	if _, err := NewWorldAgent(llm, repo).Run(context.Background(), &GenerationState{GenerationID: "generation", NovelID: "7", ChapterID: "11", ChapterIndex: 4, Draft: characterEvidenceDraft()}); err != nil {
		t.Fatal(err)
	}
	got := repo.savedSetting
	if got == nil || got.NovelID != "7" || got.Category != "宝物" || got.Description == "" || got.CurrentState == "" {
		t.Fatalf("new ledger entry = %#v", got)
	}
}

func TestWorldAgentReturnsRepositoryErrors(t *testing.T) {
	listErr := errors.New("list failed")
	agent := NewWorldAgent(memoryAgentTestLLM{}, &worldRepositoryFake{listErr: listErr})
	if _, err := agent.Run(context.Background(), &GenerationState{GenerationID: "generation", NovelID: "7", ChapterID: "11", ChapterIndex: 4, Draft: characterEvidenceDraft()}); !errors.Is(err, listErr) {
		t.Fatalf("list error = %v, want %v", err, listErr)
	}

	saveErr := errors.New("save setting failed")
	agent = NewWorldAgent(memoryAgentTestLLM{response: `[{"category":"地理","name":"青云山","description":"群山中的修炼宗门","current_state":"山门已经封闭","identity_evidence":"青云山","static_evidence":"群山中的修炼宗门","state_evidence":"山门已经封闭"}]`}, &worldRepositoryFake{saveErr: saveErr})
	if _, err := agent.Run(context.Background(), &GenerationState{GenerationID: "generation", NovelID: "7", ChapterID: "11", ChapterIndex: 4, Draft: characterEvidenceDraft()}); !errors.Is(err, saveErr) {
		t.Fatalf("save setting error = %v, want %v", err, saveErr)
	}
}

func TestWorldAgentSegmentsLongDraftAndMergesUpdates(t *testing.T) {
	ledger := "  青云山 终年云雾环绕的修炼宗门 第一段山门封闭 玄天镜 可映照灵力轨迹的古镜 由林云持有 "
	filler := strings.Repeat("正文铺垫", worldExtractSegmentRunes)
	tail := "  第二段山门重新开放"
	draft := ledger + filler + tail

	segments := splitExtractionSegments(draft, worldExtractSegmentRunes, worldExtractMaxSegments)
	if len(segments) < 2 {
		t.Fatalf("expected draft to split into multiple segments, got %d", len(segments))
	}
	if !strings.Contains(segments[len(segments)-1], "山门重新开放") {
		t.Fatalf("last segment should contain the final update")
	}

	repo := &worldRepositoryFake{}
	// 按段预置回复：首段给出设定+状态，末段更新同一设定的状态，中间段无更新。
	first := `[{"category":"地理","name":"青云山","description":"终年云雾环绕的修炼宗门","current_state":"第一段结束时山门封闭","identity_evidence":"青云山","static_evidence":"终年云雾环绕的修炼宗门","state_evidence":"第一段山门封闭"},{"category":"宝物","name":"玄天镜","description":"可映照灵力轨迹的古镜","current_state":"第一段结束时由林云持有","identity_evidence":"玄天镜","static_evidence":"可映照灵力轨迹的古镜","state_evidence":"由林云持有"}]`
	empty := "[]"
	last := `[{"category":"地理","name":"青云山","description":"终年云雾环绕的修炼宗门","current_state":"第二段结束时山门重新开放","identity_evidence":"青云山","static_evidence":"终年云雾环绕的修炼宗门","state_evidence":"山门重新开放"}]`
	// 段间并发后响应不能按调用顺序分配，改为按段内容路由：含“第一段”的段给首段回复，
	// 含“第二段”的段给末段回复，其余段返回空更新。
	llm := &promptRoutingLLM{route: func(userPrompt string) (string, error) {
		switch {
		case strings.Contains(userPrompt, "第一段山门封闭"):
			return first, nil
		case strings.Contains(userPrompt, "第二段山门重新开放"):
			return last, nil
		default:
			return empty, nil
		}
	}}

	updates, err := NewWorldAgent(llm, repo).extractUpdates(context.Background(), segments, nil, draft)
	if err != nil {
		t.Fatal(err)
	}
	if len(updates) != 2 {
		t.Fatalf("merged updates = %d, want 2 (deduped by name)", len(updates))
	}
	var qingYun *WorldSettingUpdate
	for i := range updates {
		if updates[i].Name == "青云山" {
			qingYun = &updates[i]
		}
	}
	if qingYun == nil || qingYun.CurrentState != "第二段结束时山门重新开放" {
		t.Fatalf("merged 青云山 = %#v, want later segment state", qingYun)
	}
}

func TestWorldAgentContinuesWhenOneSegmentFails(t *testing.T) {
	ledger := "  第一段山门封闭 正文说明"
	filler := strings.Repeat("正文铺垫", worldExtractSegmentRunes)
	tail := "  玄天镜 可映照灵力轨迹的古镜 第二段由林云持有"
	draft := ledger + filler + tail

	segments := splitExtractionSegments(draft, worldExtractSegmentRunes, worldExtractMaxSegments)
	if len(segments) < 2 {
		t.Fatalf("expected multiple segments, got %d", len(segments))
	}

	repo := &worldRepositoryFake{}
	// 第一段失败，其余段都返回宝物设定（按段内容路由，避免并发下依赖调用顺序）。
	llm := &promptRoutingLLM{route: func(userPrompt string) (string, error) {
		if strings.Contains(userPrompt, "第一段山门封闭") {
			return "", errors.New("segment timeout")
		}
		return `[{"category":"宝物","name":"玄天镜","description":"可映照灵力轨迹的古镜","current_state":"本章结束时由林云持有","identity_evidence":"玄天镜","static_evidence":"可映照灵力轨迹的古镜","state_evidence":"由林云持有"}]`, nil
	}}

	updates, err := NewWorldAgent(llm, repo).extractUpdates(context.Background(), segments, nil, draft)
	if err != nil {
		t.Fatalf("one segment failure should not fail the chapter: %v", err)
	}
	if len(updates) != 1 || updates[0].Name != "玄天镜" {
		t.Fatalf("updates = %#v, want single 玄天镜 from successful segments", updates)
	}
}

func TestSplitWorldExtractSegments(t *testing.T) {
	if got := splitExtractionSegments("   ", 100, 6); got != nil {
		t.Fatalf("blank draft = %#v, want nil", got)
	}
	short := "第一段\n第二段"
	if got := splitExtractionSegments(short, 100, 6); len(got) != 1 || strings.TrimSpace(got[0]) != short {
		t.Fatalf("short draft = %#v, want single segment", got)
	}
	long := strings.Repeat("甲", 4500)
	got := splitExtractionSegments(long, 1800, 6)
	if len(got) != 3 {
		t.Fatalf("len = %d, want 3", len(got))
	}
	for _, segment := range got {
		if n := len([]rune(segment)); n > 1800 {
			t.Fatalf("segment length %d exceeds 1800", n)
		}
	}
	capped := splitExtractionSegments(strings.Repeat("乙", 20000), 1800, 6)
	if len(capped) > 6 {
		t.Fatalf("segments = %d, want <= 6", len(capped))
	}
}

func TestWorldEvidenceToleratesPunctuationDifference(t *testing.T) {
	// 正文含全角引号与标点；模型证据先去引号、空格，应仍被判为有依据。
	draft := "灰袍人手里那几块“劣质灵石”能用三天，加上自己修炼消耗。"
	updates := []WorldSettingUpdate{{
		Category: "宝物", Name: "劣质灵石",
		Description:      "低阶灵石",
		CurrentState:     "够用三天",
		IdentityEvidence: "劣质灵石",
		StaticEvidence:   "劣质灵石",
		StateEvidence:    "能用三天加上自己修炼消耗",
	}}
	if err := validateWorldSettingUpdatesForDraft(nil, draft, draft)(&updates); err != nil {
		t.Fatalf("punctuation-tolerant evidence rejected: %v", err)
	}
	updates[0].StateEvidence = "完全不存在的内容"
	if err := validateWorldSettingUpdatesForDraft(nil, draft, draft)(&updates); err == nil {
		t.Fatal("fabricated evidence should be rejected")
	}
}

func TestCharacterAgentParallelSegmentsMergeInOrder(t *testing.T) {
	ledger := "  第一段：林云停在密室入口"
	filler := strings.Repeat("正文铺垫", worldExtractSegmentRunes)
	tail := "  第二段：林云走出密室"
	draft := ledger + filler + tail

	segments := splitExtractionSegments(draft, worldExtractSegmentRunes, worldExtractMaxSegments)
	if len(segments) < 2 {
		t.Fatalf("expected multiple segments, got %d", len(segments))
	}

	repo := &characterRepositoryFake{}
	// 按段内容路由：首段给入口状态，末段给走出密室状态，中间段空。
	llm := &promptRoutingLLM{route: func(userPrompt string) (string, error) {
		switch {
		case strings.Contains(userPrompt, "第一段：林云停在密室入口"):
			return `{"characters":[{"name":"林云","current_status":"停在密室入口","identity_evidence":"林云","state_evidence":"林云停在密室入口"}],"relationships":[]}`, nil
		case strings.Contains(userPrompt, "第二段：林云走出密室"):
			return `{"characters":[{"name":"林云","current_status":"走出密室","identity_evidence":"林云","state_evidence":"林云走出密室"}],"relationships":[]}`, nil
		default:
			return `{"characters":[],"relationships":[]}`, nil
		}
	}}

	state := &GenerationState{GenerationID: "g", NovelID: "7", ChapterID: "11", ChapterIndex: 4, Draft: draft}
	if _, err := NewCharacterAgent(llm, repo).Run(context.Background(), state); err != nil {
		t.Fatal(err)
	}
	if repo.savedCharacter == nil {
		t.Fatal("character state was not saved")
	}
	if repo.savedCharacter.CurrentStatus != "走出密室" {
		t.Fatalf("saved status = %q, want later segment state 走出密室", repo.savedCharacter.CurrentStatus)
	}
}

func TestCharacterAgentExtractsAndNormalizesAliases(t *testing.T) {
	repo := &characterRepositoryFake{}
	llm := &queuedStructuredLLM{responses: []string{
		`{"characters":[{"name":"林云","current_status":"停在密室入口","aliases":[" 林师兄 ","师父","林师兄",""],"identity_evidence":"林云","state_evidence":"林云停在密室入口"}],"relationships":[]}`,
	}}
	state := &GenerationState{GenerationID: "g", NovelID: "7", ChapterID: "11", ChapterIndex: 4, Draft: "林云停在密室入口。"}
	if _, err := NewCharacterAgent(llm, repo).Run(context.Background(), state); err != nil {
		t.Fatal(err)
	}
	if repo.savedCharacter == nil {
		t.Fatal("character was not saved")
	}
	got := repo.savedCharacter.Aliases
	if len(got) != 2 || got[0] != "林师兄" || got[1] != "师父" {
		t.Fatalf("aliases = %#v, want [林师兄 师父]", got)
	}
}

func TestValidateCharacterExtractionRejectsTooManyAliases(t *testing.T) {
	aliases := make([]string, 0, maxCharacterAliases+1)
	for i := 0; i <= maxCharacterAliases; i++ {
		aliases = append(aliases, fmt.Sprintf("别称%d", i))
	}
	extracted := &CharacterExtraction{Characters: []CharacterUpdate{{
		Name:          "林云",
		CurrentStatus: "状态",
		Aliases:       aliases,
	}}}
	if err := validateCharacterExtraction(extracted); err == nil {
		t.Fatal("expected too-many-aliases validation error")
	}
}
