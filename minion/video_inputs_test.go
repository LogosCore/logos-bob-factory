package main

import (
	"reflect"
	"testing"
)

// The cameras as rows: sizes the largest first, each once; a stepwise
// camera's range; formats once each; what the host does not say empty.
func TestVideoInputRows(t *testing.T) {
	got := videoInputRows([]videoInput{
		{name: "HP HD Camera", path: "/dev/video0", bus: "usb-0000:00:14.0-7", formats: []string{"MJPG", "YUYV", "MJPG"},
			sizes: [][2]int{{640, 480}, {1280, 720}, {640, 480}, {480, 640}, {320, 240}}, fps: 29.97, isDefault: true},
		{name: "Virtual camera", stepwise: true, sizes: [][2]int{{16, 16}, {1920, 1080}}},
		{name: "USB Camera"},
	})
	want := [][]any{
		{"HP HD Camera", "/dev/video0", "MJPG, YUYV", "1280x720, 640x480, 480x640, 320x240", int64(30), "usb-0000:00:14.0-7", true},
		{"Virtual camera", nil, nil, "16x16 to 1920x1080", nil, nil, false},
		{"USB Camera", nil, nil, nil, nil, nil, false},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("rows\n%#v\nwant\n%#v", got, want)
	}
	if len(videoInputColumns) != len(want[0]) {
		t.Fatalf("%d columns, %d cells", len(videoInputColumns), len(want[0]))
	}
}
