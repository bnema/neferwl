package domain

import (
	"reflect"
	"testing"
)

// A field CastInventory.Equal or Clone forgets would hide its changes from
// cast targets, or share memory with them: walk every field.
func TestCastInventoryEqualAndCloneCoverFields(t *testing.T) {
	for _, typ := range []reflect.Type{reflect.TypeFor[CastInventory](), reflect.TypeFor[CastOutput]()} {
		for i := range typ.NumField() {
			t.Run(typ.Name()+"."+typ.Field(i).Name, func(t *testing.T) {
				var a, b CastInventory
				target := reflect.ValueOf(&b).Elem()
				if typ == reflect.TypeFor[CastOutput]() {
					a.Outputs, b.Outputs = make([]CastOutput, 1), make([]CastOutput, 1)
					target = reflect.ValueOf(&b.Outputs[0]).Elem()
				}
				populateConfigField(t, target.Field(i))
				if a.Equal(b) || b.Equal(a) {
					t.Fatal("changed field ignored")
				}
				c := b.Clone()
				if !b.Equal(c) || !reflect.DeepEqual(b, c) {
					t.Fatal("clone differs")
				}
				if f := target.Field(i); f.Kind() == reflect.Slice {
					f.Index(0).SetZero()
					if b.Equal(c) {
						t.Fatal("clone shares the slice")
					}
				}
			})
		}
	}
}
