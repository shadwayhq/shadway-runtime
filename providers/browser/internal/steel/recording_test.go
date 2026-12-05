package steel

import "testing"

func TestCheckPlaylist(t *testing.T) {
	cases := []struct {
		name     string
		playlist string
		ok       bool
	}{
		{"signed https segments", "#EXTM3U\n#EXT-X-MAP:URI=\"https://store.example/init.mp4?sig=1\"\n#EXTINF:4.000,\nhttps://store.example/segment_1.m4s?sig=2\n#EXT-X-ENDLIST\n", true},
		{"not a playlist", "<html></html>", false},
		{"http segment", "#EXTM3U\n#EXTINF:4.000,\nhttp://store.example/segment_1.m4s\n", false},
		{"relative segment", "#EXTM3U\n#EXTINF:4.000,\nsegment_1.m4s\n", false},
		{"javascript map", "#EXTM3U\n#EXT-X-MAP:URI=\"javascript:alert(1)\"\n", false},
		{"map without uri", "#EXTM3U\n#EXT-X-MAP:BYTERANGE=\"1@0\"\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := checkPlaylist([]byte(tc.playlist)); (err == nil) != tc.ok {
				t.Fatalf("checkPlaylist() error = %v, want ok %v", err, tc.ok)
			}
		})
	}
}
