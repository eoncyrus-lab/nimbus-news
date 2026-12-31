package channel

import (
	"testing"
	"unicode/utf8"
)

func TestDeduplicateContentSingleStripAndValidUTF8(t *testing.T) {
	// 1. 中文精确前缀：只剥离一次标题，完整保留后续正文且 UTF-8 合法
	title := "美联储公布会议纪要"
	content := "美联储公布会议纪要：多数官员认为通胀风险偏向上行，利率路径存在上调可能。"
	got := DeduplicateContent(title, content)
	want := "多数官员认为通胀风险偏向上行，利率路径存在上调可能。"
	if got != want {
		t.Fatalf("chinese prefix dedup = %q, want %q", got, want)
	}
	if !utf8.ValidString(got) {
		t.Fatalf("invalid utf8: %q", got)
	}

	// 2. 长中文标题（>10 rune，触发第 4 步长度条件）绝不能被连切 2-3 次
	longTitle := "2026年12月中国制造业采购经理指数运行情况"
	longContent := "2026年12月中国制造业采购经理指数运行情况：12月份制造业PMI为49.5%，比上月上升0.1个百分点。"
	gotLong := DeduplicateContent(longTitle, longContent)
	wantLong := "12月份制造业PMI为49.5%，比上月上升0.1个百分点。"
	if gotLong != wantLong {
		t.Fatalf("long chinese prefix dedup = %q, want %q", gotLong, wantLong)
	}

	// 3. 标点/大小写差异匹配（规范化分支）
	enTitle := "US imposes 15% copper tariff!"
	enContent := "US imposes 15% copper tariff — prices surged in Asian trading."
	gotEN := DeduplicateContent(enTitle, enContent)
	wantEN := "prices surged in Asian trading."
	if gotEN != wantEN {
		t.Fatalf("normalized prefix dedup = %q, want %q", gotEN, wantEN)
	}

	// 4. 完全相同返回空
	if gotSame := DeduplicateContent(title, title); gotSame != "" {
		t.Fatalf("exact duplicate = %q, want empty", gotSame)
	}
}
