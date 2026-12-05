package mailboxphoto

import (
	"context"
	"net/http"
	"os"
	"testing"
)

// TestReadLive reads a real mailbox photo through Composio. It runs only with
// MAILBOXPHOTO_LIVE_KEY, MAILBOXPHOTO_LIVE_TOOLKIT and
// MAILBOXPHOTO_LIVE_CONNECTION set.
func TestReadLive(t *testing.T) {
	key := os.Getenv("MAILBOXPHOTO_LIVE_KEY")
	if key == "" {
		t.Skip("MAILBOXPHOTO_LIVE_KEY unset")
	}
	photo, err := Reader{APIKey: key}.Read(context.Background(), os.Getenv("MAILBOXPHOTO_LIVE_TOOLKIT"), os.Getenv("MAILBOXPHOTO_LIVE_CONNECTION"))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("read %d bytes of %s", len(photo), http.DetectContentType(photo))
}
