package crew

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"

	toml "github.com/pelletier/go-toml/v2"

	"github.com/loaful/corex/internal/core"
)

// RoutingFile is the file in a crews directory that routes roles to a
// harness, a model, and an effort (builtin/routing.toml documents it).
const RoutingFile = "routing.toml"

// AnyRole is the routing table for a role with none of its own.
const AnyRole = "*"

// Route is how a role starts: on the first of Harnesses that fits, with
// that harness's Launch.
type Route struct {
	// Role is the table that routes it: the role's own name, or AnyRole.
	Role      string
	Harnesses []core.Kind
	Launches  map[core.Kind]core.Launch
	// Layer and Path are where the table comes from; Path is empty for the
	// built-in file.
	Layer, Path string
}

// Launch is what kind runs the role on; a harness without a table of its
// own gets the CLI's defaults.
func (r Route) Launch(kind core.Kind) core.Launch { return r.Launches[kind] }

// Routing returns role's route: the first layer with a table for role wins
// it whole; without one in any layer, the first layer's [role."*"]. Every
// layer's routing.toml is read and checked, so a broken file refuses every
// launch instead of a lower layer standing in for it unseen.
func (l Library) Routing(role string) (Route, error) {
	var own, fallback *Route
	for _, layer := range l {
		routes, err := readRouting(layer)
		if err != nil {
			return Route{}, err
		}
		if r, ok := routes[role]; ok && own == nil && role != "" {
			own = &r
		}
		if r, ok := routes[AnyRole]; ok && fallback == nil {
			fallback = &r
		}
	}
	switch {
	case own != nil:
		return *own, nil
	case fallback != nil:
		return *fallback, nil
	}
	return Route{}, fmt.Errorf("no routing for role %q and no [role.%q] in any %s", role, AnyRole, RoutingFile)
}

// Routes is layer's routing.toml, read and checked as Routing reads it:
// nil when the layer has none.
func (layer Layer) Routes() (map[string]Route, error) { return readRouting(layer) }

// RoutingPath is where layer's routing.toml is, or would be: the file's
// path, or "built-in routing.toml" for the built-in layer.
func (layer Layer) RoutingPath() string {
	if layer.Dir == "" {
		return "built-in " + RoutingFile
	}
	return filepath.Join(layer.Dir, RoutingFile)
}

// RoutedRoles is every role with a routing table of its own in any layer,
// sorted, without AnyRole.
func (l Library) RoutedRoles() ([]string, error) {
	var out []string
	for _, layer := range l {
		routes, err := readRouting(layer)
		if err != nil {
			return nil, err
		}
		for role := range routes {
			if role != AnyRole && !slices.Contains(out, role) {
				out = append(out, role)
			}
		}
	}
	slices.Sort(out)
	return out, nil
}

// HasRouting reports whether role has a routing table of its own in any
// layer (not only the AnyRole fallback).
func (l Library) HasRouting(role string) (bool, error) {
	roles, err := l.RoutedRoles()
	return slices.Contains(roles, role), err
}

type routingTable struct {
	Role map[string]roleTable `toml:"role"`
}

type roleTable struct {
	Harness []string     `toml:"harness"`
	Claude  *launchTable `toml:"claude"`
	Codex   *launchTable `toml:"codex"`
	Agy     *launchTable `toml:"agy"`
	Pi      *launchTable `toml:"pi"`
}

type launchTable struct {
	Model  string `toml:"model"`
	Effort string `toml:"effort"`
}

// readRouting reads layer's routing.toml, if it has one: strictly, so a
// misspelt key is an error, and every model and effort checked for its CLI.
func readRouting(layer Layer) (map[string]Route, error) {
	b, err := fs.ReadFile(layer.FS, RoutingFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	path := layer.RoutingPath()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if keys := unknownRoutingKeys(b); len(keys) > 0 {
		return nil, fmt.Errorf("%s: unknown key %s (a [role.<name>] holds harness and claude, codex, agy, pi tables of model and effort)", path, strings.Join(keys, ", "))
	}
	var t routingTable
	dec := toml.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&t); err != nil {
		var missing *toml.StrictMissingError
		if errors.As(err, &missing) {
			var keys []string
			for _, e := range missing.Errors {
				keys = append(keys, strings.Join(e.Key(), "."))
			}
			return nil, fmt.Errorf("%s: unknown key %s (a [role.<name>] holds harness and claude, codex, agy, pi tables of model and effort)", path, strings.Join(keys, ", "))
		}
		var de *toml.DecodeError
		if errors.As(err, &de) {
			row, col := de.Position()
			return nil, fmt.Errorf("%s:%d:%d: %w", path, row, col, err)
		}
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	out := map[string]Route{}
	for role, rt := range t.Role {
		r, err := rt.route(role)
		if err != nil {
			return nil, fmt.Errorf("%s: [role.%q]: %w", path, role, err)
		}
		r.Layer = layer.Name
		if layer.Dir != "" {
			r.Path = filepath.Join(layer.Dir, RoutingFile)
		}
		out[role] = r
	}
	return out, nil
}

// unknownRoutingKeys are the keys of a routing file spelt other than its
// tables name them: go-toml matches struct keys case-insensitively, so
// Harness or MODEL would otherwise pass as a second spelling of a key.
// A file that does not parse is left to the strict decode to report.
func unknownRoutingKeys(b []byte) []string {
	var raw map[string]any
	if toml.Unmarshal(b, &raw) != nil {
		return nil
	}
	var out []string
	check := func(prefix string, m map[string]any, allowed ...string) {
		for k := range m {
			if !slices.Contains(allowed, k) {
				out = append(out, prefix+k)
			}
		}
	}
	check("", raw, "role")
	roles, _ := raw["role"].(map[string]any)
	for role, v := range roles {
		rt, _ := v.(map[string]any)
		check("role."+role+".", rt, "harness", "claude", "codex", "agy", "pi")
		for _, h := range []string{"claude", "codex", "agy", "pi"} {
			if lt, ok := rt[h].(map[string]any); ok {
				check("role."+role+"."+h+".", lt, "model", "effort")
			}
		}
	}
	slices.Sort(out)
	return out
}

func (rt roleTable) route(role string) (Route, error) {
	if role != AnyRole && (role == "" || Name(role) != role) {
		return Route{}, fmt.Errorf("a role is lowercase letters, digits and dashes, or %q", AnyRole)
	}
	if len(rt.Harness) == 0 {
		return Route{}, errors.New("harness names no harness")
	}
	r := Route{Role: role, Launches: map[core.Kind]core.Launch{}}
	for _, h := range rt.Harness {
		k, err := core.ParseKind(h)
		if err != nil {
			return Route{}, err
		}
		if slices.Contains(r.Harnesses, k) {
			return Route{}, fmt.Errorf("harness lists %s twice", k)
		}
		r.Harnesses = append(r.Harnesses, k)
	}
	for k, t := range map[core.Kind]*launchTable{core.Claude: rt.Claude, core.Codex: rt.Codex, core.Agy: rt.Agy, core.Pi: rt.Pi} {
		if t == nil {
			continue
		}
		l, err := core.ParseLaunch(k, t.Model, t.Effort)
		if err != nil {
			return Route{}, fmt.Errorf("%s: %w", k, err)
		}
		r.Launches[k] = l
	}
	return r, nil
}
