package episodetitle

import "testing"

func TestBeautify(t *testing.T) {
	ep3 := int64(3)
	if got := Beautify("Season 1 S1", nil, &ep3, nil); got != "第3集" {
		t.Errorf("garbage rebuild = %q", got)
	}
	if got := Beautify("正常标题", nil, &ep3, nil); got != "正常标题" {
		t.Errorf("real title = %q", got)
	}
}
