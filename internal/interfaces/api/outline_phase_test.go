package api

import "testing"

func TestImportOutlinePhases(t *testing.T) {
	outline := `阶段1｜开局
阶段目标：确立生存策略
事件链：
1. 觉醒金手指
2. 找到突破口
因果牵引：希望推动探索
阶段终点：锁定副本

阶段２｜副本
参考章节：４-６
阶段目标：获得修炼环境
事件链：
1. 进入副本
2. 通过考核
因果牵引：考核引出传承
阶段终点：获得认可`

	phases := importOutlinePhases(outline)
	if len(phases) != 2 {
		t.Fatalf("phase count = %d", len(phases))
	}
	first := phases[0]
	if first.ID != "legacy-phase-1" || first.Ordinal != 1 || first.Title != "开局" || first.Goal != "确立生存策略" || len(first.Events) != 2 || first.CausalHook != "希望推动探索" || first.EndState != "锁定副本" {
		t.Fatalf("first phase = %#v", first)
	}
	second := phases[1]
	if second.ID != "legacy-phase-2" || second.ChapterStart != 4 || second.ChapterEnd != 6 || second.Events[1] != "通过考核" {
		t.Fatalf("second phase = %#v", second)
	}
}

func TestImportOutlinePhasesRejectsInvalidOrdinal(t *testing.T) {
	for _, outline := range []string{
		"阶段0｜无效\n阶段目标：目标\n事件链：\n1. 事件\n2. 事件\n因果牵引：牵引\n阶段终点：终点",
		"阶段999999999999999999999｜无效\n阶段目标：目标\n事件链：\n1. 事件\n2. 事件\n因果牵引：牵引\n阶段终点：终点",
		"阶段1｜第一\n阶段目标：目标\n事件链：\n1. 事件\n2. 事件\n因果牵引：牵引\n阶段终点：终点\n阶段1｜重复",
	} {
		if phases := importOutlinePhases(outline); len(phases) != 0 {
			t.Fatalf("phases = %#v", phases)
		}
	}
}
func TestImportOutlinePhasesLeavesUnstructuredOutlineEmpty(t *testing.T) {
	if phases := importOutlinePhases("第1章：主角出发\n第2章：主角调查"); len(phases) != 0 {
		t.Fatalf("phases = %#v", phases)
	}
}
