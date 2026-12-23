// Copyright 2024-2026 George (earentir) Pantazis (https://earentir.dev)
// SPDX-License-Identifier: GPL-2.0-only

package config

import (
	"encoding/json"
	"reflect"
	"testing"
)

// Every setting must be read back from the file. One that is not would have no effect, and saving would erase it.
func TestEverySettingIsRead(t *testing.T) {
	var want Config
	fillStruct(t, reflect.ValueOf(&want).Elem())
	raw, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	var got Config
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	w, g := reflect.ValueOf(want), reflect.ValueOf(got)
	for i := 0; i < w.NumField(); i++ {
		if !reflect.DeepEqual(w.Field(i).Interface(), g.Field(i).Interface()) {
			t.Errorf("%s: wrote %v, read %v", w.Type().Field(i).Tag.Get("json"), w.Field(i), g.Field(i))
		}
	}
}

func fillStruct(t *testing.T, v reflect.Value) {
	t.Helper()
	for i := 0; i < v.NumField(); i++ {
		f := v.Field(i)
		switch f.Kind() {
		case reflect.String:
			f.SetString("x")
		case reflect.Bool:
			f.SetBool(true)
		case reflect.Int:
			f.SetInt(7)
		case reflect.Uint16:
			f.SetUint(7)
		case reflect.Float64:
			f.SetFloat(0.5)
		case reflect.Slice:
			f.Set(reflect.ValueOf([]string{"x"}))
		case reflect.Struct:
			fillStruct(t, f)
		case reflect.Pointer:
			f.Set(reflect.New(f.Type().Elem()))
			fillStruct(t, f.Elem())
		default:
			t.Fatalf("no test value for %s", v.Type().Field(i).Name)
		}
	}
}
