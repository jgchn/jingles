package adapter

import (
	"maps"
	"slices"

	"github.com/jgchn/jingles/adapterkit/core"
)

// TypeKind is the CEL type of a schema field.
type TypeKind string

const (
	KindString    TypeKind = "string"
	KindBool      TypeKind = "bool"
	KindInt       TypeKind = "int"
	KindTimestamp TypeKind = "timestamp"
	KindDuration  TypeKind = "duration"
	KindList      TypeKind = "list"   // of Elem
	KindMap       TypeKind = "map"    // string keys, Elem values
	KindObject    TypeKind = "object" // named Fields
	KindDyn       TypeKind = "dyn"    // anything; not checked further
)

// Type is a field's type. Elem is set for lists and maps, Fields for objects.
type Type struct {
	Kind   TypeKind        `json:"kind"`
	Elem   *Type           `json:"elem,omitempty"`
	Fields map[string]Type `json:"fields,omitempty"`
}

var (
	String    = Type{Kind: KindString}
	Bool      = Type{Kind: KindBool}
	Int       = Type{Kind: KindInt}
	Timestamp = Type{Kind: KindTimestamp}
	Duration  = Type{Kind: KindDuration}
	Dyn       = Type{Kind: KindDyn}
)

// ListOf is a list of elem.
func ListOf(elem Type) Type { return Type{Kind: KindList, Elem: &elem} }

// MapOf is a map from strings to elem.
func MapOf(elem Type) Type { return Type{Kind: KindMap, Elem: &elem} }

// Object has exactly the given fields.
func Object(fields map[string]Type) Type { return Type{Kind: KindObject, Fields: fields} }

// FieldNames lists an object's fields, sorted, for error messages.
func (t Type) FieldNames() []string { return slices.Sorted(maps.Keys(t.Fields)) }

// KindSchema lists the fields of one kind's snapshot that CEL may use (what
// Snapshot.CEL() emits), so agent files are type-checked when they load.
type KindSchema struct {
	Kind   core.SubjectKind `json:"kind"`
	Fields map[string]Type  `json:"fields"`
}

// Type is the snapshot as one object.
func (k KindSchema) Type() Type { return Object(k.Fields) }
