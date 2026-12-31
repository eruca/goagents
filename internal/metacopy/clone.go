// Package metacopy isolates mutable metadata containers without changing
// concrete Go types (as a JSON round trip would).
package metacopy

import "reflect"

// Clone copies nested maps, slices and arrays. Other values, including
// application-specific handles and structs, must be treated as immutable.
// Unlike durable stores, in-memory callers may supply cycles or shared slices.
func Clone(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	return clone(reflect.ValueOf(src), make(map[visit]reflect.Value)).Interface().(map[string]any)
}

type visit struct {
	typ    reflect.Type
	ptr    uintptr
	length int
}

func clone(v reflect.Value, seen map[visit]reflect.Value) reflect.Value {
	switch v.Kind() {
	case reflect.Interface:
		if v.IsNil() {
			return v
		}
		return clone(v.Elem(), seen)
	case reflect.Map, reflect.Slice:
		if v.IsNil() {
			return v
		}
		key := visit{v.Type(), v.Pointer(), v.Len()}
		if existing, ok := seen[key]; ok {
			return existing
		}
		if v.Kind() == reflect.Map {
			out := reflect.MakeMapWithSize(v.Type(), v.Len())
			seen[key] = out
			it := v.MapRange()
			for it.Next() {
				out.SetMapIndex(it.Key(), clone(it.Value(), seen))
			}
			return out
		}
		out := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		seen[key] = out
		switch v.Type().Elem().Kind() {
		case reflect.Map, reflect.Interface, reflect.Slice, reflect.Array:
			for i := range v.Len() {
				out.Index(i).Set(clone(v.Index(i), seen))
			}
		default:
			reflect.Copy(out, v)
		}
		return out
	case reflect.Array:
		out := reflect.New(v.Type()).Elem()
		for i := range v.Len() {
			out.Index(i).Set(clone(v.Index(i), seen))
		}
		return out
	default:
		return v
	}
}
