package memory

import (
	"GopherAI/model"
	"strings"
	"testing"
)

func TestWindowAndExplicitPreference(t *testing.T) {
	msgs := make([]model.Message, 20)
	for i := range msgs {
		msgs[i] = model.Message{IsUser: i%2 == 0, Content: strings.Repeat("字", 1000)}
	}
	if Window(msgs) != 8 || len([]rune(Digest("", msgs))) > 1600 {
		t.Fatal("unbounded history")
	}
	if Valid(model.Preference{Name: "密码", Value: "abc"}) || !Valid(model.Preference{Name: "语言", Value: "Go"}) {
		t.Fatal("invalid preference")
	}
}
