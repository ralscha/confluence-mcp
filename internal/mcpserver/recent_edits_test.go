package mcpserver

import (
	"confluence-mcp/internal/confluence"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestRecentEditsChecksMyVersionDate(t *testing.T) {
	now := time.Now().UTC()
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/wiki/rest/api/user/current":
			fmt.Fprint(w, `{"accountId":"me"}`)
		case "/wiki/rest/api/search":
			fmt.Fprint(w, `{"results":[{"content":{"id":"1","title":"Recent"}},{"content":{"id":"2","title":"Old"}}]}`)
		case "/wiki/api/v2/pages/1/versions":
			fmt.Fprintf(w, `{"results":[{"authorId":"someone","createdAt":%q},{"authorId":"me","createdAt":%q}]}`, now.Format(time.RFC3339), now.AddDate(0, 0, -4).Format(time.RFC3339))
		case "/wiki/api/v2/pages/2/versions":
			fmt.Fprintf(w, `{"results":[{"authorId":"someone","createdAt":%q},{"authorId":"me","createdAt":%q}]}`, now.Format(time.RFC3339), now.AddDate(0, 0, -50).Format(time.RFC3339))
		default:
			http.NotFound(w, r)
		}
	})
	_, out, err := recentEdits(client)(t.Context(), nil, RecentEditsInput{})
	if err != nil || len(out.Pages) != 1 || out.Pages[0].ID != "1" {
		t.Fatalf("pages=%+v err=%v", out, err)
	}
	p := citedPage(client, &confluence.Page{ID: "1", Title: "Recent", Version: &confluence.Version{Number: 3}})
	if !strings.Contains(p.Citation, "Recent (v3)") || !strings.HasSuffix(p.Citation, "pageId=1") {
		t.Fatal(p.Citation)
	}
}
