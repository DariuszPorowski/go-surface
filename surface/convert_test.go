package surface

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/dariuszporowski/go-surface/internal/diff"
)

// fill sets every exported field reachable from v to a distinct non-zero
// value. Fields the JSON contract omits (json:"-") stay zero.
func fill(t *testing.T, v reflect.Value, seed *int) {
	t.Helper()
	*seed++
	switch v.Kind() {
	case reflect.String:
		v.SetString(fmt.Sprintf("s%d", *seed))
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int:
		v.SetInt(int64(*seed))
	case reflect.Pointer:
		pointer := reflect.New(v.Type().Elem())
		fill(t, pointer.Elem(), seed)
		v.Set(pointer)
	case reflect.Slice:
		slice := reflect.MakeSlice(v.Type(), 2, 2)
		for i := range slice.Len() {
			fill(t, slice.Index(i), seed)
		}
		v.Set(slice)
	case reflect.Struct:
		for i := range v.NumField() {
			field := v.Type().Field(i)
			if field.IsExported() && field.Tag.Get("json") != "-" {
				fill(t, v.Field(i), seed)
			}
		}
	default:
		t.Fatalf("model field kind %s is not covered by the parity test", v.Kind())
	}
}

// mutate changes v in place through every slice element and pointer, so any
// memory shared with another value becomes visible there.
func mutate(v reflect.Value) {
	switch v.Kind() {
	case reflect.String:
		v.SetString(v.String() + "-mutated")
	case reflect.Bool:
		v.SetBool(!v.Bool())
	case reflect.Int:
		v.SetInt(-v.Int())
	case reflect.Pointer:
		if !v.IsNil() {
			mutate(v.Elem())
		}
	case reflect.Slice:
		for i := range v.Len() {
			mutate(v.Index(i))
		}
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				mutate(v.Field(i))
			}
		}
	}
}

func filled[T any](t *testing.T) T {
	var value T
	seed := 0
	fill(t, reflect.ValueOf(&value).Elem(), &seed)
	return value
}

func marshal(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestModelParity proves that the public model and the engine model describe
// the same JSON contract field for field, that conversions lose nothing in
// either direction, and that conversions to the engine share no memory with
// the caller's values.
func TestModelParity(t *testing.T) {
	if SchemaVersion != diff.SchemaVersion {
		t.Fatalf("SchemaVersion %d differs from the engine's %d", SchemaVersion, diff.SchemaVersion)
	}
	t.Run("request", func(t *testing.T) {
		public := filled[Request](t)
		before := marshal(t, public)
		engine := engineRequest(public)
		if got := marshal(t, engine); got != before {
			t.Fatalf("request JSON differs:\npublic %s\nengine %s", before, got)
		}
		mutate(reflect.ValueOf(&engine).Elem())
		if after := marshal(t, public); after != before {
			t.Fatal("engine request shares memory with the caller's request")
		}
	})
	t.Run("result-from-engine", func(t *testing.T) {
		engine := filled[diff.Result](t)
		public := publicResult(engine)
		if a, b := marshal(t, engine), marshal(t, public); a != b {
			t.Fatalf("result JSON differs:\nengine %s\npublic %s", a, b)
		}
		if back := engineResult(public); !reflect.DeepEqual(back, engine) {
			t.Fatalf("engine result does not survive a round trip:\n%+v\n%+v", engine, back)
		}
	})
	t.Run("result-to-engine", func(t *testing.T) {
		public := filled[Result](t)
		before := marshal(t, public)
		engine := engineResult(public)
		if got := marshal(t, engine); got != before {
			t.Fatalf("result JSON differs:\npublic %s\nengine %s", before, got)
		}
		if back := publicResult(engine); !reflect.DeepEqual(back, public) {
			t.Fatalf("public result does not survive a round trip:\n%+v\n%+v", public, back)
		}
		mutate(reflect.ValueOf(&engine).Elem())
		if after := marshal(t, public); after != before {
			t.Fatal("engine result shares memory with the caller's result")
		}
	})
	t.Run("engine-only-fields", func(t *testing.T) {
		// Fields hidden from JSON are engine state and must stay out of the
		// public model.
		for _, model := range []reflect.Type{reflect.TypeFor[Request](), reflect.TypeFor[Result]()} {
			var visit func(reflect.Type)
			seen := map[reflect.Type]bool{}
			visit = func(typ reflect.Type) {
				for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice {
					typ = typ.Elem()
				}
				if typ.Kind() != reflect.Struct || seen[typ] {
					return
				}
				seen[typ] = true
				for field := range typ.Fields() {
					if tag := field.Tag.Get("json"); tag == "" || tag == "-" || strings.HasPrefix(tag, ",") {
						t.Errorf("%s.%s has no JSON contract name", typ.Name(), field.Name)
					}
					visit(field.Type)
				}
			}
			visit(model)
		}
	})
}
