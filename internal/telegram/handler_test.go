package telegram

import "testing"

func TestParseCommandChecksBotUsername(t *testing.T) {
	for _, test := range []struct {
		name string
		text string
		want string
	}{
		{"bare command", "/revoke", "/revoke"},
		{"own username", "/revoke@Push_Bot", "/revoke"},
		{"another bot", "/revoke@other_bot", ""},
		{"empty suffix", "/revoke@", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := parseCommand(test.text, "push_bot"); got != test.want {
				t.Fatalf("command = %q, want %q", got, test.want)
			}
		})
	}
}
