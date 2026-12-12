package mail

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/nyakooo/meldmail/internal/sse"
	"github.com/nyakooo/meldmail/internal/storage"
)

func TestCompletedFlagsDelivery(t *testing.T) {
	for _, move := range []bool{false, true} {
		s := Service{Events: sse.New()}
		ch, cancel, err := s.Events.Subscribe()
		if err != nil {
			t.Fatal(err)
		}
		events := make([]flagEvent, 50)
		for i := range events {
			events[i] = flagEvent{Email: storage.Email{ID: int64(i + 1), Subject: strings.Repeat("x", 5400), IsRead: true, FolderRole: "archive"}, Archived: move}
		}
		events[3].ToAddrs = strings.Repeat("&", 65536)
		if err := s.publishCompletedFlags(events); err != nil {
			t.Fatal(err)
		}
		cancel()
		count := 0
		for msg := range ch {
			var batch struct {
				Updates []flagEvent `json:"updates"`
			}
			if err := json.Unmarshal(msg.Data, &batch); err != nil {
				t.Fatal(err)
			}
			for _, e := range batch.Updates {
				count++
				if msg.Type != "flag_updated" || e.ID != int64(count) || !e.IsRead || e.Pending || e.Archived != move {
					t.Fatalf("incorrect update %d", count)
				}
				if move && (e.FolderRole != "archive" || e.Subject != events[0].Subject) {
					t.Fatal("missing destination data")
				}
				if !move && e.Subject != "" {
					t.Fatal("unnecessary message metadata")
				}
			}
		}
		if count != len(events) {
			t.Fatalf("received %d updates", count)
		}
	}
}
