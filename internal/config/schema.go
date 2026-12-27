// SPDX-License-Identifier: Apache-2.0

package config

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
)

// Schema returns the JSON Schema of the configuration file. It holds the names of the
// Go types and the rules of Rules, and it must never refuse what Load accepts: a shape
// it does not know gets no rule. Every value may be null.
func Schema() ([]byte, error) {
	g := schemaGen{rules: map[string]Rule{}, conditional: map[string][]Rule{}}
	for _, r := range Rules() {
		if r.when != nil {
			g.conditional[r.when.at] = append(g.conditional[r.when.at], r)
			continue
		}
		g.rules[r.Path] = r
	}
	s := g.node(reflect.TypeFor[Config](), "", nil)
	s["description"] = "Rendered into the ConfigMap mounted at /etc/runlore/runlore.yaml. " +
		"Generated from internal/config; rewrite with: go test ./internal/config -run TestSchemaIsUpToDate -update"
	return json.MarshalIndent(s, "", "  ")
}

type schemaGen struct {
	rules       map[string]Rule
	conditional map[string][]Rule // by the path of the object that holds the switch
}

// typed is a schema of one of the JSON types, or null.
func typed(types ...string) map[string]any {
	return map[string]any{"type": append(types, "null")}
}

// durationPattern is what parseDuration accepts, less the negative durations.
var durationPattern = func() string {
	number := `([0-9]+(\.[0-9]*)?|\.[0-9]+)`
	unit := `(ns|us|µs|μs|ms|s|m|h)`
	segments := `(` + number + unit + `)+`
	zero := `(0+(\.0*)?|\.0+)`
	return `^(\+?(0|` + segments + `)|-(0|(` + zero + unit + `)+)|[0-9]+d(` + segments + `)?)$`
}()

func (g schemaGen) node(t reflect.Type, path string, inside []reflect.Type) map[string]any {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	rule, ruled := g.rules[path]
	switch {
	case t == reflect.TypeFor[Duration]():
		// The only number that is a duration is 0.
		s := typed("string", "integer")
		s["pattern"], s["minimum"], s["maximum"] = durationPattern, 0, 0
		return s
	case t == reflect.TypeFor[AnnounceMode]():
		words := slices.Concat([]string{string(AnnounceOff), string(AnnounceChannel), string(AnnounceThread), string(AnnounceBoth)},
			yamlTrue, yamlFalse)
		s := typed("boolean", "string")
		s["pattern"] = "^(" + strings.Join(slices.Compact(words), "|") + ")?$"
		return s
	case opaque(t) || slices.Contains(inside, t):
		return map[string]any{}
	}
	switch t.Kind() {
	case reflect.Struct:
		return g.object(t, path, inside)
	case reflect.Map:
		s := typed("object")
		if elem := g.node(t.Elem(), path+".*", inside); len(elem) > 0 {
			s["additionalProperties"] = elem
		}
		return s
	case reflect.Slice:
		s := typed("array")
		s["items"] = g.node(t.Elem(), path+".*", inside)
		return s
	case reflect.Bool:
		s := typed("boolean", "string")
		s["pattern"] = "^(" + strings.Join(slices.Concat(yamlTrue, yamlFalse), "|") + ")$"
		return s
	case reflect.Int, reflect.Int64, reflect.Float64:
		// "number" for integers too: yaml.v3 accepts a fraction there and drops it.
		s := typed("number")
		constrain(s, rule)
		return s
	case reflect.String:
		if !ruled {
			return typed("string", "number", "boolean") // any scalar is read as text
		}
		s := typed("string")
		constrain(s, rule)
		return s
	default:
		return map[string]any{}
	}
}

// constrain adds what r says to s.
func constrain(s map[string]any, r Rule) {
	if r.OneOf != nil {
		enum := []any{""}
		for _, v := range r.OneOf {
			enum = append(enum, v)
		}
		s["enum"] = append(enum, nil)
	}
	if r.Match != "" {
		s["pattern"] = "^(" + r.Match + ")?$"
	}
	if r.Min != nil {
		s["minimum"] = *r.Min
	}
	if r.Max != nil {
		s["maximum"] = *r.Max
	}
}

func (g schemaGen) object(t reflect.Type, path string, inside []reflect.Type) map[string]any {
	properties := map[string]any{}
	open := false
	for _, f := range yamlFields(t) {
		if f.name == "" {
			open = true // the inline map takes every other name
			continue
		}
		properties[f.name] = g.node(f.field.Type, strings.TrimPrefix(path+"."+f.name, "."), append(inside, t))
	}
	s := typed("object")
	s["properties"] = properties
	s["additionalProperties"] = open

	// One if/then for each switch: the settings it guards are merged under it.
	var all []any
	thens := map[*condition]map[string]any{}
	for _, r := range g.conditional[path] {
		then, ok := thens[r.when]
		if !ok {
			then = map[string]any{}
			thens[r.when] = then
			all = append(all, map[string]any{"if": r.when.schema, "then": then})
		}
		segs := strings.Split(strings.TrimPrefix(r.Path, path+"."), ".")
		for _, seg := range segs {
			then = child(child(then, "properties"), seg)
		}
		constrain(then, r)
	}
	if all != nil {
		s["allOf"] = all
	}
	return s
}

// child returns the object under key in m, adding it when it is not there.
func child(m map[string]any, key string) map[string]any {
	c, ok := m[key].(map[string]any)
	if !ok {
		c = map[string]any{}
		m[key] = c
	}
	return c
}
