package share_test

import (
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/PeterSR/whilst/plugin"
	"github.com/PeterSR/whilst/share"
)

func TestRoundTrip(t *testing.T) {
	at := time.Date(2026, 12, 8, 20, 0, 0, 123, time.UTC)
	for _, want := range []share.Exported{
		{Name: "absent", Type: "bool"},
		{Name: "present_null", Has: true, Type: "dyn"},
		{
			Name: "shapes", Has: true, Changed: at, Provisional: true, Type: "map", Event: true,
			Value: map[string]any{"kind": "ordinary map key", "data": []any{
				int64(80), float64(80), int64(math.MinInt64), uint64(math.MaxUint64),
				true, "80", at, -time.Nanosecond, nil, map[string]any{}, []any{},
			}},
		},
	} {
		t.Run(want.Name, func(t *testing.T) {
			data, err := share.Encode(want)
			if err != nil {
				t.Fatal(err)
			}
			got, err := share.Decode(data)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("decode %s = %#v, %v, want %#v", data, got, err, want)
			}
		})
	}
}

func TestCodecRejectsBadValues(t *testing.T) {
	for _, n := range []float64{math.NaN(), math.Inf(-1), math.Inf(1)} {
		if _, err := share.Encode(share.Exported{Has: true, Value: []any{n}}); err == nil {
			t.Errorf("encoded %v", n)
		}
	}
	for _, data := range []string{
		`null`,
		`{}`,
		`{"has":true}`,
		`{"has":true,"value":{"kind":"int","data":null}}`,
		`{"has":true,"value":{"kind":"double","data":1e999}}`,
		`{"has":true,"value":{"kind":"unknown","data":42}}`,
	} {
		if _, err := share.Decode([]byte(data)); err == nil {
			t.Errorf("decoded %s", data)
		}
	}
}

func TestUpdate(t *testing.T) {
	now := time.Now()
	got := share.Update("local", share.Exported{Name: "remote", Has: true, Changed: now, Provisional: true})
	want := plugin.Update{Fact: "local", Changed: now, Provisional: true}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("update = %+v, want %+v", got, want)
	}
	got = share.Update("local", share.Exported{Name: "remote"})
	if got.Fact != "local" || got.Gone == "" || got.Err != nil {
		t.Fatalf("unavailable update = %+v", got)
	}
}
