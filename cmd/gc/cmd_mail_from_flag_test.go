package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
	"github.com/gastownhall/gascity/internal/session"
)

// reply --from accepts what send's --from accepts: a local-city qualifier
// strips to the bare form, and an identity this city cannot resolve is
// refused before anything is written.
func TestCmdMailReply_ExplicitFromResolvesLikeSend(t *testing.T) {
	cityPath := writeCrossCityTestCity(t)
	store, err := openCityStoreAt(cityPath)
	if err != nil {
		t.Fatalf("openCityStoreAt: %v", err)
	}
	orig, err := beadmail.New(store).Send("x", "human", "status", "local thread")
	if err != nil {
		t.Fatalf("seed Send: %v", err)
	}

	var stdout, stderr bytes.Buffer
	if code := cmdMailReplyFromJSON([]string{orig.ID}, "qlandia/nobody", "", "refused", false, false, &stdout, &stderr); code == 0 {
		t.Fatalf("reply --from qlandia/nobody = 0, want invalid sender; stdout=%s", stdout.String())
	}
	if !strings.Contains(stderr.String(), `gc mail reply: invalid sender "nobody"`) {
		t.Fatalf("stderr = %q, want the invalid-sender refusal", stderr.String())
	}
	if n := countMessageBeads(t, cityPath); n != 1 {
		t.Fatalf("message beads after refused reply = %d, want 1 (the original only)", n)
	}

	stdout.Reset()
	stderr.Reset()
	if code := cmdMailReplyFromJSON([]string{orig.ID}, "qlandia/human", "", "operator reply", false, false, &stdout, &stderr); code != 0 {
		t.Fatalf("reply --from qlandia/human = %d; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if n := countMessageBeads(t, cityPath); n != 2 {
		t.Fatalf("message beads after reply = %d, want 2", n)
	}
	after, err := openCityStoreAt(cityPath)
	if err != nil {
		t.Fatalf("openCityStoreAt after reply: %v", err)
	}
	all, err := after.List(beads.ListQuery{Type: "message", TierMode: beads.TierBoth})
	if err != nil {
		t.Fatalf("List messages: %v", err)
	}
	for _, b := range all {
		if b.ID != orig.ID && b.From != "human" {
			t.Fatalf("reply From = %q, want the local qualifier stripped to human", b.From)
		}
	}
}

// A live session may reply only as itself: --from human forges the operator and
// --from <peer> forges that seat, exactly as on gc mail send (ga-vwlgmh). The
// session's own name still replies.
func TestCmdMailReply_FromRejectsIdentityNotOwnedByLiveSession(t *testing.T) {
	clearMailIdentityEnv(t)
	cityPath := writeCrossCityTestCity(t)
	store, err := openCityStoreAt(cityPath)
	if err != nil {
		t.Fatalf("openCityStoreAt: %v", err)
	}
	createMailIdentitySession(t, store, "qlandia/peer", "peer", "peer-session")
	createMailIdentitySession(t, store, "qlandia/worker", "worker", "worker-session")
	orig, err := beadmail.New(store).Send("peer", "worker", "status", "local thread")
	if err != nil {
		t.Fatalf("seed Send: %v", err)
	}
	t.Setenv("GC_ALIAS", "worker")

	for _, from := range []string{"human", "qlandia/human", "peer", "westeros/mayor"} {
		for _, notify := range []bool{false, true} {
			var stdout, stderr bytes.Buffer
			if code := cmdMailReplyFromJSON([]string{orig.ID}, from, "", "forged", notify, false, &stdout, &stderr); code == 0 {
				t.Fatalf("reply --from %s (notify=%v) as worker = 0, want a refusal; stdout=%s", from, notify, stdout.String())
			}
			if !strings.Contains(stderr.String(), "gc mail reply: --from") || !strings.Contains(stderr.String(), "does not match this session's own identity") {
				t.Fatalf("reply --from %s (notify=%v) stderr = %q, want the own-identity refusal", from, notify, stderr.String())
			}
			if n := countMessageBeads(t, cityPath); n != 1 {
				t.Fatalf("message beads after reply --from %s = %d, want 1 (the original only)", from, n)
			}
		}
	}

	// A caller whose identity names no live session fails closed.
	t.Setenv("GC_ALIAS", "ghost")
	var stdout, stderr bytes.Buffer
	if code := cmdMailReplyFromJSON([]string{orig.ID}, "human", "", "forged", false, false, &stdout, &stderr); code == 0 {
		t.Fatalf("reply --from human as an unresolvable caller = 0, want a refusal; stdout=%s", stdout.String())
	}
	if n := countMessageBeads(t, cityPath); n != 1 {
		t.Fatalf("message beads after the unresolvable caller's reply = %d, want 1 (the original only)", n)
	}

	t.Setenv("GC_ALIAS", "worker")
	stdout.Reset()
	stderr.Reset()
	if code := cmdMailReplyFromJSON([]string{orig.ID}, "worker", "", "own reply", false, false, &stdout, &stderr); code != 0 {
		t.Fatalf("reply --from worker as worker = %d; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if n := countMessageBeads(t, cityPath); n != 2 {
		t.Fatalf("message beads after own reply = %d, want 2", n)
	}
}

// gc handoff --target --from takes the same own-identity check as gc mail
// send: a seat may not hand off as the operator or a peer, its own name works,
// and a caller with no session identity (the operator's terminal) may still
// name human (ga-vwlgmh). A self-handoff mails as the session, so --from is
// refused there.
func TestCmdHandoff_FromNamesTargetSender(t *testing.T) {
	clearMailIdentityEnv(t)
	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_BEADS_SCOPE_ROOT", "")
	t.Setenv("GC_MAIL", "")
	cityPath := t.TempDir()
	if err := os.WriteFile(filepath.Join(cityPath, "city.toml"), []byte("[workspace]\nname = \"test-city\"\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(city.toml): %v", err)
	}
	t.Setenv("GC_CITY", cityPath)
	store, err := openCityStoreAt(cityPath)
	if err != nil {
		t.Fatalf("openCityStoreAt: %v", err)
	}
	for _, alias := range []string{"sender", "recipient"} {
		if _, err := store.Create(beads.Bead{
			Type:     session.BeadType,
			Labels:   []string{session.LabelSession},
			Metadata: map[string]string{"alias": alias, "session_name": alias + "-gc-42"},
		}); err != nil {
			t.Fatalf("Create %s: %v", alias, err)
		}
	}
	t.Setenv("GC_ALIAS", "sender")

	var stdout, stderr bytes.Buffer
	for _, from := range []string{"human", "recipient"} {
		stderr.Reset()
		if code := cmdHandoffRemoteFrom([]string{"context cycle"}, "recipient", from, false, &stdout, &stderr); code == 0 {
			t.Fatalf("handoff --target --from %s as sender = 0, want a refusal; stdout=%s", from, stdout.String())
		}
		if !strings.Contains(stderr.String(), "gc handoff: --from") || !strings.Contains(stderr.String(), "does not match this session's own identity") {
			t.Fatalf("handoff --from %s stderr = %q, want the own-identity refusal", from, stderr.String())
		}
		assertNoMessageBeads(t, cityPath)
	}

	t.Setenv("GC_ALIAS", "")
	stderr.Reset()
	if code := cmdHandoffRemoteFrom([]string{"context cycle"}, "recipient", "human", false, &stdout, &stderr); code != 0 {
		t.Fatalf("handoff --target --from human with no session identity = %d; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if stored := mailSendTestFindMessage(t, cityPath); stored.From != "human" {
		t.Fatalf("From = %q, want human", stored.From)
	}

	t.Setenv("GC_ALIAS", "sender")
	stderr.Reset()
	if code := cmdHandoff(handoffRun{args: []string{"context cycle"}, from: "human", stdout: &stdout, jsonOut: &stdout, stderr: &stderr}); code == 0 || !strings.Contains(stderr.String(), "--from needs --target") {
		t.Fatalf("self-handoff --from = %d, stderr=%q; want the --target refusal", code, stderr.String())
	}

	stderr.Reset()
	if code := cmdHandoffRemoteFrom([]string{"context cycle"}, "recipient", "sender", false, &stdout, &stderr); code != 0 {
		t.Fatalf("handoff --target --from sender as sender = %d; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	after, err := openCityStoreAt(cityPath)
	if err != nil {
		t.Fatalf("openCityStoreAt after own handoff: %v", err)
	}
	all, err := after.List(beads.ListQuery{Type: "message", TierMode: beads.TierBoth})
	if err != nil {
		t.Fatalf("List messages: %v", err)
	}
	from := map[string]int{}
	for _, b := range all {
		from[b.From]++
	}
	if len(all) != 2 || from["human"] != 1 || from["sender"] != 1 {
		t.Fatalf("messages by From = %v, want one from human and one from sender", from)
	}
}
