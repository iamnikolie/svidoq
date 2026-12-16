package cmd

import (
	"strings"
	"testing"

	pgdrv "github.com/iamnikolie/svidoq/internal/driver/postgres"
)

// The reference lists the PostgreSQL function deny-list as shipped: a name
// added to the code and not to the reference, or the other way, fails here.
func TestSkillListsEveryDeniedFunction(t *testing.T) {
	_, after, ok := strings.Cut(skillDoc, "Refused functions")
	if !ok {
		t.Fatal("skill.md has no 'Refused functions' list")
	}

	list, _, _ := strings.Cut(after, "\n\n")

	want := pgdrv.DeniedFunctions()
	for _, name := range want {
		if !strings.Contains(list, "`"+name+"`") {
			t.Errorf("skill.md does not list %s", name)
		}
	}

	if got := strings.Count(list, "`") / 2; got != len(want)+2 { // +2: `*` and `lo_get` in the heading line
		t.Errorf("skill.md lists %d names, the code denies %d", got-2, len(want))
	}
}
