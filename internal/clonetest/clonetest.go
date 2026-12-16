// Package clonetest proves that a typed Clone method is a full deep copy. It
// builds values through reflect, so a field added later is checked without
// anyone listing it here.
package clonetest

import (
	"fmt"
	"reflect"
	"testing"
)

// maxDepth stops a recursive type. The check fails there, because a value left
// unfilled would be a field nobody verified.
const maxDepth = 20

// Check fails t unless Clone returns an equal value that shares no pointer,
// slice or map with its source. It runs with every field filled, with every
// slice and map empty but not nil, and with the zero value.
func Check[T interface{ Clone() T }](t *testing.T) {
	t.Helper()
	for _, c := range []struct {
		name   string
		length int
	}{{"filled", 2}, {"empty", 0}, {"zero", -1}} {
		t.Run(c.name, func(t *testing.T) {
			build := func() T {
				var v T
				if c.length >= 0 {
					n := 0
					if err := fill(reflect.ValueOf(&v).Elem(), c.length, &n, 0, "value"); err != nil {
						t.Fatal(err)
					}
				}
				return v
			}
			orig, want := build(), build()
			got := orig.Clone()
			if !reflect.DeepEqual(orig, got) {
				t.Fatalf("clone differs:\n got %#v\nwant %#v", got, orig)
			}
			for _, path := range shared(reflect.ValueOf(&orig).Elem(), reflect.ValueOf(&got).Elem(), "value") {
				t.Errorf("clone shares %s with its source", path)
			}
			scramble(reflect.ValueOf(&got).Elem())
			if !reflect.DeepEqual(orig, want) {
				t.Errorf("writing to the clone changed the source")
			}
		})
	}
}

// fill sets every part of v to a value that is not zero. n makes each leaf
// differ, so a Clone that mixes two fields up is not equal.
func fill(v reflect.Value, length int, n *int, depth int, path string) error {
	if depth > maxDepth {
		return fmt.Errorf("%s: type is too deep to fill", path)
	}
	*n++
	switch v.Kind() {
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(int64(*n%100 + 1))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(uint64(*n%100 + 1))
	case reflect.Float32, reflect.Float64:
		v.SetFloat(float64(*n))
	case reflect.String:
		v.SetString(fmt.Sprintf("s%d", *n))
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		return fill(v.Elem(), length, n, depth+1, path)
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), length, length))
		for i := range length {
			if err := fill(v.Index(i), length, n, depth+1, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	case reflect.Array:
		for i := range v.Len() {
			if err := fill(v.Index(i), length, n, depth+1, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	case reflect.Map:
		v.Set(reflect.MakeMap(v.Type()))
		for range length {
			key, value := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
			if err := fill(key, length, n, depth+1, path+" key"); err != nil {
				return err
			}
			if err := fill(value, length, n, depth+1, path+" value"); err != nil {
				return err
			}
			v.SetMapIndex(key, value)
		}
	case reflect.Struct:
		for i := range v.NumField() {
			name := path + "." + v.Type().Field(i).Name
			if !v.Field(i).CanSet() {
				return fmt.Errorf("%s: unexported field cannot be checked", name)
			}
			if err := fill(v.Field(i), length, n, depth+1, name); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("%s: kind %s is not handled; teach Clone and this check about it", path, v.Kind())
	}
	return nil
}

// shared lists the references a and b have in common. a and b are equal.
func shared(a, b reflect.Value, path string) []string {
	var out []string
	switch a.Kind() {
	case reflect.Pointer:
		if a.IsNil() {
			return nil
		}
		if a.Pointer() == b.Pointer() {
			return []string{path}
		}
		return shared(a.Elem(), b.Elem(), path)
	case reflect.Slice:
		// A slice with no capacity has no memory to share.
		if a.Cap() > 0 && b.Cap() > 0 && a.Pointer() == b.Pointer() {
			return []string{path}
		}
		for i := range a.Len() {
			out = append(out, shared(a.Index(i), b.Index(i), fmt.Sprintf("%s[%d]", path, i))...)
		}
	case reflect.Array:
		for i := range a.Len() {
			out = append(out, shared(a.Index(i), b.Index(i), fmt.Sprintf("%s[%d]", path, i))...)
		}
	case reflect.Map:
		if a.IsNil() {
			return nil
		}
		if a.Pointer() == b.Pointer() {
			return []string{path}
		}
		for it := a.MapRange(); it.Next(); {
			out = append(out, shared(it.Value(), b.MapIndex(it.Key()), fmt.Sprintf("%s[%v]", path, it.Key()))...)
		}
	case reflect.Struct:
		for i := range a.NumField() {
			out = append(out, shared(a.Field(i), b.Field(i), path+"."+a.Type().Field(i).Name)...)
		}
	}
	return out
}

// scramble writes over everything v can reach.
func scramble(v reflect.Value) {
	switch v.Kind() {
	case reflect.Pointer:
		if !v.IsNil() {
			scramble(v.Elem())
		}
	case reflect.Slice, reflect.Array:
		for i := range v.Len() {
			scramble(v.Index(i))
		}
	case reflect.Map:
		for _, key := range v.MapKeys() {
			v.SetMapIndex(key, reflect.Value{})
		}
	case reflect.Struct:
		for i := range v.NumField() {
			scramble(v.Field(i))
		}
	default:
		v.SetZero()
	}
}
