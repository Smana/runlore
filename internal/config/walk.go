// SPDX-License-Identifier: Apache-2.0

package config

import (
	"reflect"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// yamlField is one setting of a struct, by the name it has in the file.
type yamlField struct {
	name   string // "" for the inline map that takes every other name
	parent reflect.Type
	field  reflect.StructField
	index  []int
}

// yamlFields lists the settings of a struct, with inline structs flattened.
func yamlFields(t reflect.Type) []yamlField {
	var out []yamlField
	for i := range t.NumField() {
		f := t.Field(i)
		name, opts, _ := strings.Cut(f.Tag.Get("yaml"), ",")
		if !f.IsExported() || name == "-" {
			continue
		}
		inline := strings.Contains(opts, "inline")
		if inline && f.Type.Kind() == reflect.Struct {
			for _, sub := range yamlFields(f.Type) {
				sub.index = append([]int{i}, sub.index...)
				out = append(out, sub)
			}
			continue
		}
		if name == "" && !inline {
			name = strings.ToLower(f.Name)
		}
		out = append(out, yamlField{name: name, parent: t, field: f, index: []int{i}})
	}
	return out
}

// opaque reports whether the fields of t say nothing about what the file may hold:
// yaml.Node, which also contains itself, and types that parse themselves. Network
// parses itself only to map a legacy key, so its fields are its shape.
func opaque(t reflect.Type) bool {
	if t == reflect.TypeFor[yaml.Node]() {
		return true
	}
	return t != reflect.TypeFor[Network]() && reflect.PointerTo(t).Implements(reflect.TypeFor[yaml.Unmarshaler]())
}

// walkSettings calls visit for every setting below t. inside holds the structs being
// walked, so that a type that contains itself cannot make the walk endless.
func walkSettings(t reflect.Type, path string, inside []reflect.Type,
	visit func(path string, parent reflect.Type, field string, typ reflect.Type)) {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Map {
		if t.Kind() != reflect.Pointer {
			path += ".*"
		}
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct || opaque(t) || slices.Contains(inside, t) {
		return
	}
	for _, f := range yamlFields(t) {
		if f.name == "" {
			continue
		}
		p := strings.TrimPrefix(path+"."+f.name, ".")
		visit(p, f.parent, f.field.Name, f.field.Type)
		walkSettings(f.field.Type, p, append(inside, t), visit)
	}
}
