package main

import (
	"reflect"
	"testing"
)

// An input as waveIn says it: its name alone (no other to show), no mute,
// state or port; a name the same as its input shown once.
func TestAudioInputRows(t *testing.T) {
	got := audioInputRows([]audioInput{
		{input: "Microphone (Realtek(R) Audio)", isDefault: true, channels: 2},
		{input: "Line In", name: "Line In"},
	})
	want := [][]any{
		{"Microphone (Realtek(R) Audio)", nil, nil, true, nil, nil, nil, nil, int64(2), nil},
		{"Line In", nil, nil, false, nil, nil, nil, nil, nil, nil},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("rows\n%#v\nwant\n%#v", got, want)
	}
	if len(audioInputColumns) != len(want[0]) {
		t.Fatalf("%d columns, %d cells", len(audioInputColumns), len(want[0]))
	}
}
