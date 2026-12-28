package core

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// capabilityRow is a role class's row of the capability table, written down
// apart from RoleCaps, and the roles that witness it.
type capabilityRow struct {
	row              Capabilities
	crew, startsPeer bool
	roles            []string
}

// capabilityRows are the expected rows: a personal agent and a consultant
// take no part in crew work, and every other role (none, a crew role, a
// custom one) is an ordinary member. Whether an agent leads its Epic is the
// session's fact (the lead rule), not its role's: agent retire refuses a
// lead by that.
var capabilityRows = map[RoleClass]capabilityRow{
	ClassMember: {
		row:  Capabilities{Standing: StandCrew, Listed: true, Announced: true, Supervised: true, Unrest: true, Summons: true, Retirable: true, Mail: MailSession},
		crew: true, startsPeer: true,
		roles: []string{RoleNone, "implementer", "architect", "reviewer", "translator"},
	},
	ClassPersonal: {
		row:   Capabilities{Standing: StandPersonal, Mail: MailNamed},
		roles: []string{PersonalRole, CoordinatorRole},
	},
	ClassConsultant: {
		row:   Capabilities{Standing: StandConsultant, Listed: true, Mail: MailHubPersonal},
		roles: []string{ConsultantRole},
	},
}

// capabilityGaps is the capability table's coverage gate: every role class
// (RoleClasses) needs an expected row and a witness role, and the member
// class an unlabelled witness and a custom-labelled one.
func capabilityGaps(rows map[RoleClass]capabilityRow) []string {
	var gaps []string
	for _, c := range RoleClasses() {
		r, ok := rows[c]
		switch {
		case !ok:
			gaps = append(gaps, fmt.Sprintf("class %s: no expected row", c))
		case len(r.roles) == 0:
			gaps = append(gaps, fmt.Sprintf("class %s: no witness role", c))
		}
	}
	member := rows[ClassMember].roles
	if !slices.Contains(member, RoleNone) {
		gaps = append(gaps, "class member: no unlabelled witness")
	}
	if !slices.ContainsFunc(member, func(r string) bool { return r != RoleNone && !slices.Contains(builtinMemberRoles, r) }) {
		gaps = append(gaps, "class member: no custom-role witness")
	}
	return gaps
}

// Every role keeps its class's row, the consultant's included, and every
// class of the table is covered.
func TestRoleCapsRows(t *testing.T) {
	if gaps := capabilityGaps(capabilityRows); len(gaps) != 0 {
		t.Errorf("capability coverage gate: %q", gaps)
	}
	for class, want := range capabilityRows {
		for _, role := range want.roles {
			c := RoleCaps(role)
			if ClassOf(role) != class || c != want.row || c.Crew() != want.crew || c.StartsPeers() != want.startsPeer {
				t.Errorf("%q (class %s, want %s): %+v crew %v starts peers %v", role, ClassOf(role), class, c, c.Crew(), c.StartsPeers())
			}
		}
	}
}

// The capability gate fails when a class loses its expected row (the
// consultant's, as OWL-31 left it) or its witnesses.
func TestRoleCapsCoverageGateFailsOnLostWitnesses(t *testing.T) {
	for _, c := range RoleClasses() {
		lost := maps.Clone(capabilityRows)
		delete(lost, c)
		if gaps := capabilityGaps(lost); !slices.ContainsFunc(gaps, func(g string) bool { return strings.Contains(g, "class "+c.String()+":") }) {
			t.Errorf("class %s lost its row and passed the gate: %q", c, gaps)
		}
	}
	lost := maps.Clone(capabilityRows)
	m := lost[ClassMember]
	m.roles = []string{RoleNone, "implementer"}
	lost[ClassMember] = m
	if gaps := capabilityGaps(lost); !slices.ContainsFunc(gaps, func(g string) bool { return strings.Contains(g, "custom-role") }) {
		t.Errorf("the custom-role witness removed passed the gate: %q", gaps)
	}
}

// Host facts derive from the placements of a session's live agents: a
// personal agent makes it a Hub's and a crew member an Epic's, while a plain
// agent (RoleNone) makes it neither and still keeps a personal agent out.
// What an unlabelled agent in a Hub directory intends (personal) depends on
// the session's policy and crew only; its live agents decide admission.
func TestSessionFactsFromStandings(t *testing.T) {
	with := func(roles ...string) SessionFacts {
		var f SessionFacts
		for _, r := range roles {
			f.Count(r)
		}
		return f
	}
	for name, c := range map[string]struct {
		f                   SessionFacts
		hub, epic, conflict bool
		intendsPersonal     bool
		admitPersonal       string
	}{
		"empty":               {f: with(), intendsPersonal: true},
		"personal":            {f: with(PersonalRole), hub: true, intendsPersonal: true},
		"worker":              {f: with("implementer"), epic: true, intendsPersonal: true, admitPersonal: ReasonNoPersonal},
		"plain":               {f: with(RoleNone), intendsPersonal: true, admitPersonal: ReasonPlainSession},
		"personal and worker": {f: with(PersonalRole, "implementer"), hub: true, epic: true, conflict: true, intendsPersonal: true, admitPersonal: ReasonNoPersonal},
		"personal and plain":  {f: with(PersonalRole, RoleNone), hub: true, conflict: true, intendsPersonal: true, admitPersonal: ReasonPlainSession},
		"hub policy":          {f: SessionFacts{Policy: HostHub}, hub: true, intendsPersonal: true},
		"epic policy":         {f: SessionFacts{Policy: HostEpic}, epic: true, admitPersonal: ReasonNoPersonal},
		"hub policy, crew":    {f: SessionFacts{Policy: HostHub, Crew: true}, hub: true, epic: true, conflict: true, admitPersonal: ReasonNoPersonal},
	} {
		intends := IntendedRole(c.f, RoleNone, false, false, true) == PersonalRole
		admit := AdmitRole(c.f, "", PersonalRole)
		if c.f.Hub() != c.hub || c.f.Epic() != c.epic || c.f.Conflict() != c.conflict || intends != c.intendsPersonal || admit != c.admitPersonal {
			t.Errorf("%s: hub %v epic %v conflict %v intends personal %v admit personal %q", name, c.f.Hub(), c.f.Epic(), c.f.Conflict(), intends, admit)
		}
	}
}

// A comparison with one name of the personal class would leave the other out,
// so no code makes one: IsPersonal and StandingRole ask the class.
func TestNoCodeComparesOnePersonalName(t *testing.T) {
	literal := regexp.MustCompile(`[=!]=\s*(core\.)?(PersonalRole|"personal"|"coordinator")|(PersonalRole|"personal"|"coordinator")\s*[=!]=`)
	read := 0
	for _, dir := range []string{"../../internal", "../../cmd"} {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			b, err := os.ReadFile(path)
			read++
			for i, line := range strings.Split(string(b), "\n") {
				if literal.MatchString(line) {
					t.Errorf("%s:%d compares one name of the personal class; ask core.IsPersonal: %s", path, i+1, strings.TrimSpace(line))
				}
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if read < 100 || !literal.MatchString("if rec.Role != core.PersonalRole {") {
		t.Fatalf("read %d files: the check sees nothing", read)
	}
}
