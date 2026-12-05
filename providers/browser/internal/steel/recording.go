package steel

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
)

// mapURI matches the URI attribute of an #EXT-X-MAP tag.
var mapURI = regexp.MustCompile(`URI="([^"]*)"`)

// Recording returns a session's recording as Steel's HLS media playlist. The
// playlist's init and segment URLs are absolute and pre-signed for a few
// hours, so a player fetches them directly and never holds the API key.
// Retry-safe.
func (c *Client) Recording(ctx context.Context, id string) ([]byte, error) {
	var playlist []byte
	if err := c.do(ctx, http.MethodGet, "/v1/sessions/"+id+"/hls", nil, &playlist); err != nil {
		return nil, err
	}
	if err := checkPlaylist(playlist); err != nil {
		return nil, err
	}
	return playlist, nil
}

// checkPlaylist refuses anything a player should not be handed: a body that is
// not an HLS playlist, or one that points a player at a non-HTTPS address.
// The playlist is relayed to a person's browser, so its URIs must not become a
// way to load arbitrary schemes there.
func checkPlaylist(playlist []byte) error {
	if !bytes.HasPrefix(playlist, []byte("#EXTM3U")) {
		return errors.New("steel: recording is not an HLS playlist")
	}
	for _, line := range bytes.Split(playlist, []byte("\n")) {
		line = bytes.TrimSpace(line)
		var uri []byte
		switch {
		case len(line) == 0:
			continue
		case bytes.HasPrefix(line, []byte("#EXT-X-MAP:")):
			m := mapURI.FindSubmatch(line)
			if m == nil {
				return errors.New("steel: recording map has no URI")
			}
			uri = m[1]
		case line[0] == '#':
			continue
		default:
			uri = line
		}
		u, err := url.Parse(string(uri))
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return fmt.Errorf("steel: recording references a non-HTTPS address")
		}
	}
	return nil
}
