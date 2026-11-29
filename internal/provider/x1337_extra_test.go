package provider

import (
	"strings"
	"testing"
)

// A 1337x row tagged with the XXX icon class must be flagged adult so the
// content filter catches it even though 1337x exposes no other category field.
func TestX1337IconCategoryDetectsXXX(t *testing.T) {
	rows, err := parseX1337HTML(strings.NewReader(`
<table class="table-list"><tbody>
  <tr>
    <td class="coll-1 name"><a href="/sub/8/0/" class="icon"><i class="flaticon-xxx"></i></a><a href="/torrent/1/some-pack/">Some Pack 2024</a></td>
    <td class="coll-2 seeds">3</td>
    <td class="coll-3 leeches">1</td>
    <td class="coll-4 size">1 GB</td>
  </tr>
</tbody></table>`), "https://1337x.to", "1337x")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
	if got := rows[0].Category; got != "xxx" {
		t.Fatalf("Category = %q, want xxx", got)
	}
	if !isAdultResult(rows[0]) {
		t.Error("a flaticon-xxx row should be flagged adult")
	}
}
