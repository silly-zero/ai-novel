package agents

import (
	"fmt"
	"strings"
	"unicode"
)

const (
	minEventChapterRunes  = 2500
	maxEventChapterRunes  = 4000
	maxEventSplitChapters = 8
)

// MaxSplitChapters 是自动拆章允许的最大章节数（每章 2500–4000 字）。
// 导出给持久化层校验批量保存的目标数量上限。
const MaxSplitChapters = maxEventSplitChapters

func SplitEventDraft(draft string, chapterCount int) ([]string, error) {
	if chapterCount < 2 || chapterCount > maxEventSplitChapters {
		return nil, fmt.Errorf("event chapter count must be between 2 and %d", maxEventSplitChapters)
	}
	text := strings.TrimSpace(draft)
	if text == "" {
		return nil, fmt.Errorf("event draft is empty")
	}
	runes := []rune(text)
	if len(runes) < minEventChapterRunes*chapterCount {
		return nil, fmt.Errorf("event draft is too short for %d chapters", chapterCount)
	}
	if len(runes) > maxEventChapterRunes*chapterCount {
		return nil, fmt.Errorf("event draft is too long for %d chapters", chapterCount)
	}

	boundaries := eventDraftBoundaries(runes)
	chapters := make([]string, 0, chapterCount)
	start := 0
	for remaining := chapterCount; remaining > 1; remaining-- {
		minEnd := start + minEventChapterRunes
		maxEnd := len(runes) - minEventChapterRunes*(remaining-1)
		if maxEnd-start > maxEventChapterRunes {
			maxEnd = start + maxEventChapterRunes
		}
		if minEnd > maxEnd {
			return nil, fmt.Errorf("event draft cannot satisfy chapter length bounds")
		}
		// 目标长度按剩余篇幅均分，避免前段吃满上限后把后段的可用窗口挤到没有自然边界。
		target := start + (len(runes)-start)/remaining
		if target < minEnd {
			target = minEnd
		}
		if target > maxEnd {
			target = maxEnd
		}
		end := nearestEventBoundary(boundaries, minEnd, maxEnd, target)
		if end == 0 {
			return nil, fmt.Errorf("event draft has no natural chapter boundary")
		}
		chapter := strings.TrimSpace(string(runes[start:end]))
		if chapter == "" {
			return nil, fmt.Errorf("event draft produced an empty chapter")
		}
		chapters = append(chapters, chapter)
		start = end
	}
	last := strings.TrimSpace(string(runes[start:]))
	lastRunes := len([]rune(last))
	if lastRunes < minEventChapterRunes || lastRunes > maxEventChapterRunes {
		return nil, fmt.Errorf("event draft final chapter length is invalid")
	}
	chapters = append(chapters, last)
	return chapters, nil
}

// maxGeneratedContentRunes 为单章正文上限（与 content_validation 一致）。
// LongDraftChapterCount 估算超长草稿应拆成多少章（2-3 段）；未超长返回 0。
func LongDraftChapterCount(draft string) int {
	runes := len([]rune(strings.TrimSpace(draft)))
	if runes <= maxGeneratedContentRunes {
		return 0
	}
	// 以拆章器单章上限 maxEventChapterRunes 估算段数，保证每段不超上限。
	count := (runes + maxEventChapterRunes - 1) / maxEventChapterRunes
	// 下限：段数不能多到每段低于 minEventChapterRunes。
	if maxCount := runes / minEventChapterRunes; maxCount < count {
		count = maxCount
	}
	if count < 2 {
		count = 2
	}
	if count > maxEventSplitChapters {
		count = maxEventSplitChapters
	}
	return count
}

// eventBoundary 是拆章候选边界：位置与类型。
// 段落边界（空行）比句子边界更自然，距离相近时优先选段落边界，避免拆章点落在段落中间的句号上。
type eventBoundary struct {
	offset       int
	paragraphEnd bool
}

func eventDraftBoundaries(runes []rune) []eventBoundary {
	boundaries := make([]eventBoundary, 0, len(runes)/100)
	for index, current := range runes {
		end := index + 1
		if current == '\n' && index > 0 && runes[index-1] == '\n' {
			boundaries = append(boundaries, eventBoundary{offset: end, paragraphEnd: true})
			continue
		}
		if strings.ContainsRune("。！？!?；;…", current) {
			for end < len(runes) && unicode.IsSpace(runes[end]) {
				end++
			}
			boundaries = append(boundaries, eventBoundary{offset: end})
		}
	}
	return boundaries
}

// paragraphBoundaryPenaltyRatio 是段落边界在距离比较中的“折扣”，按候选窗口宽度计算：
// 段落边界只要不比最优句子边界远出窗口宽度的 30%，就优先选它。
// 用比例而非固定值，窗口越宽允许的偏移越大，避免为了段落边界大幅偏离均分目标。
const paragraphBoundaryPenaltyRatio = 0.3

func nearestEventBoundary(boundaries []eventBoundary, minEnd, maxEnd, target int) int {
	best := 0
	bestDistance := int(^uint(0) >> 1)
	penalty := int(float64(maxEnd-minEnd) * paragraphBoundaryPenaltyRatio)
	for _, boundary := range boundaries {
		if boundary.offset < minEnd || boundary.offset > maxEnd {
			continue
		}
		distance := boundary.offset - target
		if distance < 0 {
			distance = -distance
		}
		if boundary.paragraphEnd {
			distance -= penalty
		}
		if distance < bestDistance || distance == bestDistance && boundary.offset > best {
			best = boundary.offset
			bestDistance = distance
		}
	}
	return best
}
