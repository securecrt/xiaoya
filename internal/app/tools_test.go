package app

import "testing"

func TestMatchDismissCommand(t *testing.T) {
	yes := []string{
		"退下", "退下。", "退下吧", "退下去", "你退下去。", "你退下",
		"你退下吧", "下去吧", "没事了", "你可以走了", "结束对话", "退下吧你", "退下了",
	}
	no := []string{
		"不要退下", "别退下", "退下这个说法很有意思", "没事了，我就问问天气",
		"今天天气怎么样", "", "退", "我们可以结束对话了吗",
	}
	for _, s := range yes {
		if !matchDismissCommand(s) {
			t.Errorf("expected dismiss match: %q", s)
		}
	}
	for _, s := range no {
		if matchDismissCommand(s) {
			t.Errorf("expected no dismiss match: %q", s)
		}
	}
}
