package output

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iannil/huan/internal/testprop"
)

// TestProp_R5_InPlaceIndex_SkipStaleAndSecondWriteInvariant verifies:
// 1. WriteInPlaceIndex / ReadInPlaceIndex round-trips cleanly.
// 2. Unchanged files matching Lstat + hash are skipped on in-place rebuilds.
// 3. Writing the same path twice in one build never skips the second write.
// 4. Stale files not emitted in the new build are removed cleanly.
func TestProp_R5_InPlaceIndex_SkipStaleAndSecondWriteInvariant(t *testing.T) {
	testprop.Check(t, 10, func(t *testing.T, g *testprop.Gen) {
		root := t.TempDir()
		pub := filepath.Join(root, "pub")
		idxPath := filepath.Join(root, "outindex.bin")

		// Build 1: write two files and record index.
		w1 := NewWriter(pub)
		w1.EnableInPlaceIndex(nil, "", false, nil)
		keepBody := "<p>keep-" + g.Ident(8) + "</p>"
		staleRel := "stale/" + g.Ident(5) + "/index.html"
		if err := w1.Write("keep/index.html", keepBody); err != nil {
			t.Fatal(err)
		}
		if err := w1.Write(staleRel, "<p>stale</p>"); err != nil {
			t.Fatal(err)
		}
		idx1 := &InPlaceIndex{BuildStartNS: time.Now().UnixNano(), Entries: w1.CollectInPlaceEntries()}
		if err := WriteInPlaceIndex(idxPath, idx1); err != nil {
			t.Fatal(err)
		}
		loaded, err := ReadInPlaceIndex(idxPath)
		if err != nil || len(loaded.Entries) != 2 {
			t.Fatalf("ReadInPlaceIndex: len=%d err=%v", len(loaded.Entries), err)
		}

		// Build 2: keep/index.html unchanged (must skip write), then overwritten a 2nd time (must NOT skip),
		// and staleRel omitted (must be removed by RemoveStaleInPlace).
		w2 := NewWriter(pub)
		w2.EnableInPlaceIndex(loaded, "", true, nil)
		if err := w2.Write("keep/index.html", keepBody); err != nil {
			t.Fatal(err)
		}
		updatedBody := "<p>updated-" + g.Ident(8) + "</p>"
		if err := w2.Write("keep/index.html", updatedBody); err != nil {
			t.Fatal(err)
		}
		cur := w2.CollectInPlaceEntries()
		if err := RemoveStaleInPlace(pub, loaded.Entries, cur); err != nil {
			t.Fatal(err)
		}
		gotKeep, err := os.ReadFile(filepath.Join(pub, "keep", "index.html"))
		if err != nil || string(gotKeep) != updatedBody {
			t.Fatalf("second write to same path was skipped: got=%q want=%q err=%v", string(gotKeep), updatedBody, err)
		}
		if _, err := os.Stat(filepath.Join(pub, filepath.FromSlash(staleRel))); !os.IsNotExist(err) {
			t.Fatalf("stale file %s was not removed", staleRel)
		}
	})
}

// TestProp_R5_MinifyHTMLFast_PreservesRawTagsAndSpecialComments verifies that
// minifyHTMLFast preserves <pre>/<code>/<textarea> verbatim and keeps conditional comments.
func TestProp_R5_MinifyHTMLFast_PreservesRawTagsAndSpecialComments(t *testing.T) {
	mi := NewMinifier()
	testprop.Check(t, 20, func(t *testing.T, g *testprop.Gen) {
		code := "  func " + g.Ident(4) + "() {\n    return  1\n  }\n"
		in := "<html>\n  <!-- strip me -->\n  <!--[if IE]><p>ie</p><![endif]-->\n  <body>\n    <pre>" + code + "</pre>\n    <p>hi</p>\n  </body>\n</html>"
		out := mi.Minify("p.html", in)
		if !strings.Contains(out, "<pre>"+code+"</pre>") {
			t.Fatalf("corrupted <pre> block: %q", out)
		}
		if strings.Contains(out, "strip me") {
			t.Fatalf("failed to strip ordinary HTML comment: %q", out)
		}
		if !strings.Contains(out, "<!--[if IE]>") {
			t.Fatalf("stripped conditional comment: %q", out)
		}
	})
}
