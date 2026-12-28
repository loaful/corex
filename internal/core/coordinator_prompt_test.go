package core

import "testing"

// The first prompt of a Coordinator is corex's own, whichever version typed
// it: one that v1.12.0 opened submits its prompt to the hooks of this one.
func TestThePromptOfAnEarlierCoordinatorIsNoWordOfTheUser(t *testing.T) {
	v1120 := "corex opened you as the Coordinator of the project whose folder this is, on the user's standing word. Read what waits for its desk (your start notice names it; `corex desk list` shows it again, `corex hub inbox` whole) and do it now. If nothing waits, say so in one line and stop."
	for prompt, want := range map[string]bool{
		CoordinatorPrompt: true,
		v1120:             true,
		"look at what corex opened you as the Coordinator of": false,
		"": false,
	} {
		if got := IsCoordinatorPrompt(prompt); got != want {
			t.Errorf("IsCoordinatorPrompt(%.60q) = %v, want %v", prompt, got, want)
		}
	}
}
