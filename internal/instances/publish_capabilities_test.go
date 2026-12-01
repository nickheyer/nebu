package instances

import "testing"

// A capabilities answer gives the modes a server generates in and, by mode, what a request may give its model to work
// from, a server that lists none answering none
func TestReadCapabilities(t *testing.T) {
	modes, inputs, err := readCapabilities([]byte(`{"supported_modes":["vid_gen"],"features_by_mode":{"vid_gen":{"init_image":false,"ref_images":true,"ref_videos":true,"model":"x"}}}`))
	if err != nil || len(modes) != 1 || modes[0] != "vid_gen" {
		t.Fatalf("modes %v %v", modes, err)
	}
	if got := inputs["vid_gen"]; len(got) != 3 || got["init_image"] || !got["ref_images"] || !got["ref_videos"] {
		t.Fatalf("inputs %v", inputs)
	}
	if _, inputs, err := readCapabilities([]byte(`{"supported_modes":["img_gen"]}`)); err != nil || inputs != nil {
		t.Fatalf("a server listing no features: %v %v", inputs, err)
	}
	if _, _, err := readCapabilities([]byte(`{"supported_modes":[]}`)); err == nil {
		t.Fatal("a server generating in no mode was taken")
	}
}
