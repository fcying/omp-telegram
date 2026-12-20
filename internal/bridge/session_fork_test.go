package bridge

import (
	"os"
	"path/filepath"
	"testing"
)

func writeSessionHeader(t *testing.T, dir, name, id, parent string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	header := `{"type":"title","title":"t"}` + "\n"
	header += `{"type":"session","id":"` + id + `","parentSession":"` + parent + `","continuationOf":"` + parent + `","version":3}` + "\n"
	if err := os.WriteFile(path, []byte(header), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSessionContinuesFromForkChain(t *testing.T) {
	dir := t.TempDir()
	const idA = "11111111-1111-4111-8111-111111111111"
	const idB = "22222222-2222-4222-8222-222222222222"
	const idC = "33333333-3333-4333-8333-333333333333"
	a := writeSessionHeader(t, dir, "2026-01-01T00-00-00-000Z_"+idA+".jsonl", idA, "")
	b := writeSessionHeader(t, dir, "2026-01-01T00-01-00-000Z_"+idB+".jsonl", idB, idA)
	c := writeSessionHeader(t, dir, "2026-01-01T00-02-00-000Z_"+idC+".jsonl", idC, idB)

	if !sessionContinuesFrom(c, idA) || !sessionContinuesFrom(c, idB) || !sessionContinuesFrom(c, idC) {
		t.Fatal("fork chain did not accept ancestor")
	}
	if !sessionContinuesFrom(c, "33333333-3333") {
		t.Fatal("fork chain rejected matching prefix")
	}
	if !sessionContinuesFrom(c, "11111111") {
		t.Fatal("fork chain rejected ancestor prefix")
	}
	if sessionContinuesFrom(a, idC) || sessionContinuesFrom(b, idC) {
		t.Fatal("ancestor accepted descendant request")
	}
	if sessionContinuesFrom(c, "") {
		t.Fatal("empty request accepted")
	}
	if !sessionFileContinuesFrom(c, a, idA) || !sessionFileContinuesFrom(c, b, idB) || !sessionFileContinuesFrom(c, c, idC) {
		t.Fatal("file chain did not accept ancestor file")
	}
	if sessionFileContinuesFrom(a, c, idC) {
		t.Fatal("ancestor file accepted descendant target")
	}
	if sessionFileContinuesFrom(c, a, idB) || sessionFileContinuesFrom(c, b, idA) {
		t.Fatal("path and ID from different ancestors accepted as a saved session")
	}
	fork := filepath.Join(dir, "fork.jsonl")
	for _, header := range []string{
		`{"type":"session","id":"fork","parentSession":"` + idA + `"}`,
		`{"type":"session","id":"fork","parentSession":"` + idA + `","continuationOf":"` + idB + `"}`,
	} {
		err := os.WriteFile(fork, []byte(header), 0600)
		requireStoreOK(t, err)
		if sessionContinuesFrom(fork, idA) || sessionFileContinuesFrom(fork, a, idA) {
			t.Fatal("ordinary fork or conflicting ancestry replaced the saved session")
		}
	}

	missing := writeSessionHeader(t, dir, "missing.jsonl", "44444444-4444-4444-8444-444444444444", "99999999-9999-4999-8999-999999999999")
	if sessionContinuesFrom(missing, idA) {
		t.Fatal("fork with missing parent accepted")
	}
	cycleA := writeSessionHeader(t, dir, "cycleA.jsonl", "55555555-5555-4555-8555-555555555555", "66666666-6666-4666-8666-666666666666")
	writeSessionHeader(t, dir, "cycleB.jsonl", "66666666-6666-4666-8666-666666666666", "55555555-5555-4555-8555-555555555555")
	if sessionContinuesFrom(cycleA, idA) {
		t.Fatal("cyclic fork chain accepted")
	}
}
