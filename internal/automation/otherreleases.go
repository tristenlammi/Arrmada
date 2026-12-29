package automation

import (
	"context"
	"fmt"
	"strings"

	"github.com/tristenlammi/arrmada/internal/indexer"
	"github.com/tristenlammi/arrmada/internal/parser"
)

// What an interactive search shows beyond the releases it recognised (#156): the ones the
// indexers returned that read as another title or another episode, and a search by the
// person's own words. Both only ever feed the list a person picks from; no automatic
// search reads either. A release picked from them is imported under the same checks as any
// other: one whose name isn't the title it was grabbed for waits in Needs you.

// maxOtherReleases bounds the unrecognised releases listed: enough to find a misnamed one,
// not a broad query's every result.
const maxOtherReleases = 100

type releaseQueryKey struct{}

// WithReleaseQuery makes an interactive search under ctx ask the indexers for q, exactly as
// typed, in place of the title's own queries. "" changes nothing.
func WithReleaseQuery(ctx context.Context, q string) context.Context {
	if q = strings.Join(strings.Fields(q), " "); q == "" {
		return ctx
	}
	return context.WithValue(ctx, releaseQueryKey{}, q)
}

// typedQuery is the search a person typed (WithReleaseQuery), ok false when there's none.
func typedQuery(ctx context.Context, media string, limit int) (indexer.SearchQuery, bool) {
	q, _ := ctx.Value(releaseQueryKey{}).(string)
	return indexer.SearchQuery{Text: q, MediaType: media, Limit: limit}, q != ""
}

// otherReleases collects the releases a search didn't recognise, each once, in the order
// the indexers returned them.
type otherReleases struct {
	rows []RankedRelease
	seen map[string]bool
}

func (o *otherReleases) add(rel indexer.Release, p parser.Release, why, summary string, blocked map[string]bool, nets netPolicy) {
	if len(o.rows) >= maxOtherReleases || o.seen[rel.Title] {
		return
	}
	if o.seen == nil {
		o.seen = map[string]bool{}
	}
	o.seen[rel.Title] = true
	o.rows = append(o.rows, withIndexerFacts(RankedRelease{
		Title: rel.Title, Indexer: rel.Indexer, DownloadURL: rel.DownloadURL, InfoHash: rel.InfoHash,
		InfoURL: safeInfoURL(rel.InfoURL, rel.DownloadURL), SizeGB: rel.SizeGB(), Seeders: rel.Seeders,
		Summary: summary, RejectReason: why, Blocklisted: blocked[normTitle(rel.Title)],
	}, rel, nets))
}

// notNamed says why a release wasn't recognised by its name.
func notNamed(p parser.Release, title, why string) string {
	switch {
	case why != "":
		return "Not recognised as " + title + ": " + why
	case strings.TrimSpace(p.Title) == "":
		return "Not recognised as " + title + ": no title could be read from its name"
	}
	return fmt.Sprintf("Not recognised as %s: its name reads as %q", title, p.Title)
}
