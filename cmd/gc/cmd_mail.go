package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"text/tabwriter"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/extmsg"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
	"github.com/gastownhall/gascity/internal/notify"
	"github.com/gastownhall/gascity/internal/notify/claudecloud"
	"github.com/gastownhall/gascity/internal/orders"
	"github.com/gastownhall/gascity/internal/runtime/tmux"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/telemetry"
	"github.com/spf13/cobra"
)

// Exit codes for the mail read-after-write guard. Distinct from the generic 1
// so scripts can tell "definitely lost, re-send" from "unknown, go check"
// without parsing stderr (ga-0ejdbv).
const (
	mailSendNotPersistedExit = 5
	mailSendUnconfirmedExit  = 6
)

// The send and reply commands call their runners through these variables so a
// test can drive the cobra command and check the exit code it returns (the
// verdict codes were once collapsed to 1 at this layer, ga-0ejdbv).
var (
	mailSendRunner      = cmdMailSendJSONFull
	mailReplyRunner     = cmdMailReply
	mailReplyJSONRunner = cmdMailReplyJSON
)

// mailStorageCheckCommand is the command that tells whether an unconfirmed
// message actually landed. Not gc bd show: mail beads are wisps, which bd show
// does not read. Not a plain gc mail peek either: with a controller up it is
// answered by the API's cache, which absorbed the create whether or not the row
// landed. GC_NO_API=1 forces the local, uncached mail provider, whose Get falls
// back to the wisp tier (ga-0ejdbv round 3).
func mailStorageCheckCommand(id string) string {
	return "GC_NO_API=1 gc mail peek " + id
}

// classifyMailWriteFailure turns a read-after-write verdict into an exit code
// and the guidance that verdict deserves. The two verdicts stay distinct on
// purpose: a VERIFIED-ABSENT message must be re-sent, while an UNCONFIRMED one
// may well have landed and must be CHECKED first — collapsing them would turn
// every slow verification into duplicate control-channel traffic under exactly
// the load that causes it. Returns 0 when err is not one of these verdicts, so
// the caller keeps its own handling.
func classifyMailWriteFailure(stderr io.Writer, cmdLabel string, err error) int {
	switch {
	case errors.Is(err, beadmail.ErrNotPersisted):
		fmt.Fprintf(stderr, "%s: NOT DELIVERED — %v\n", cmdLabel, err)                           //nolint:errcheck // best-effort stderr
		fmt.Fprintln(stderr, "hint: no message bead exists for this send; re-send the message.") //nolint:errcheck // best-effort stderr
		return mailSendNotPersistedExit
	case errors.Is(err, beadmail.ErrUnconfirmed), isUnconfirmedMailWrite(err):
		id, ok := mail.UnconfirmedMessageID(err)
		if !ok {
			id = "<message-id>"
		}
		fmt.Fprintf(stderr, "%s: DELIVERY UNCONFIRMED — %v\n", cmdLabel, err)                                                       //nolint:errcheck // best-effort stderr
		fmt.Fprintf(stderr, "hint: the write may have landed. Check with \"%s\" before re-sending.\n", mailStorageCheckCommand(id)) //nolint:errcheck // best-effort stderr
		fmt.Fprintln(stderr, "      "+mailStorageCheckReading)                                                                      //nolint:errcheck // best-effort stderr
		return mailSendUnconfirmedExit
	}
	return 0
}

// isUnconfirmedMailWrite reports an unconfirmed write that arrived without
// beadmail's sentinel: the remote client turns the API's 202 into a bare
// *mail.DeliveryUnconfirmedError naming the ID (ga-nee27h), and it earns the
// same verdict as a local unconfirmed write.
func isUnconfirmedMailWrite(err error) bool {
	_, ok := mail.UnconfirmedMessageID(err)
	return ok
}

// mailStorageCheckReading tells the operator how to read the check's answer.
// "absence unproven" means the lookup itself did not finish (check again
// later), and a plain "not found" can also mean the recipient already
// archived it, so neither is proof the send was lost (ga-0ejdbv round 4).
const mailStorageCheckReading = `A message shown = it landed. "absence unproven" = the lookup did not finish; check again later, and if it persists (a bd ID collision never resolves) ask the recipient or re-send marked as a possible duplicate. "not found" = it did not land, or it was already archived.`

// writeMailVerdictJSON writes the JSON failure record for a read-after-write
// verdict (5 lost, 6 unconfirmed) in the shared failure shape (ok=false plus
// error{code,message,exit_code}), carrying the message ID to check when the
// verdict is unconfirmed. It returns code, or 1 if the write failed. For any
// other code it writes nothing and returns code, leaving the caller's own
// failure handling (and run()'s generic record) in place.
func writeMailVerdictJSON(stdout, stderr io.Writer, context, command, action string, code int, err error) int {
	var errCode string
	switch code {
	case mailSendNotPersistedExit:
		errCode = "mail_not_delivered"
	case mailSendUnconfirmedExit:
		errCode = "mail_unconfirmed"
	default:
		return code
	}
	id, _ := mail.UnconfirmedMessageID(err)
	if w := writeCLIJSONLineOrExit(stdout, stderr, context, mailActionResult{
		SchemaVersion: "1",
		OK:            false,
		Command:       command,
		Action:        action,
		ID:            id,
		Error:         &jsonSchemaErrorDetail{Code: errCode, Message: err.Error(), ExitCode: code},
	}); w != 0 {
		// The verdict code still wins: exit 1 reads as "failed, re-send",
		// which duplicates an unconfirmed message.
		return code
	}
	return code
}

// nudgeFunc is an optional callback for nudging an agent after sending or
// replying to mail. When non-nil, it is called with the recipient name and
// the ID of the message the nudge announces. messageID lets the queued nudge
// carry a re-checkable reference, so delivery-time re-validation can withdraw
// it if the message is read or gone by then (gastownhall/gascity#5321).
// It returns the id of the op that records the notice, "" when none does.
// Errors are non-fatal.
type nudgeFunc func(recipient, messageID string) (opID string, err error)

const (
	mailInjectMaxMessages          = 3
	mailInjectBodyPreviewSize      = 240
	mailInjectPreviewScanSize      = 4096
	mailCheckDegradedNotice        = "[mail check degraded — store slow; run 'gc mail inbox' when the factory load drops]"
	mailCheckPartialDegradedNotice = "[mail check degraded — partial provider read; run 'gc mail inbox' after the provider recovers]"
)

// mailInjectProbeTimeout bounds the supervisor inbox read that
// `gc mail check --inject` makes before it injects (ga-c3omvr). That hook runs
// on every prompt submit and is killed at 15s (`gc hook run --timeout 15s`,
// internal/hooks/config/claude.json). The probe only decides whether to print
// a degraded notice; the injection and its archive side effects happen on the
// local path after it.
//
// It is deliberately independent of the mail read deadlines (25s server
// defaultMailReadDeadline, 30s client mailReadClientTimeout, ga-x49mfh). Those
// are sized so a slow store reaches `gc mail check`, `gc mail inbox` and the
// pollers as a typed store_slow error, and both exceed the whole hook: a probe
// that inherited them held the hook until it was killed, stalling prompt
// submit for 15s and injecting nothing that turn. A probe that runs out of
// time fails as a transport error, which ShouldFallbackForRead sends to the
// local path, so local mail still injects with at least 10s of the hook left.
const mailInjectProbeTimeout = 5 * time.Second

// mailInjectProbeDeadline is the live inject probe deadline; tests shorten it.
var mailInjectProbeDeadline = mailInjectProbeTimeout

type mailInboxJSONResult struct {
	SchemaVersion string         `json:"schema_version"`
	Recipient     string         `json:"recipient"`
	Recipients    []string       `json:"recipients"`
	Messages      []mail.Message `json:"messages"`
}

type mailThreadJSONResult struct {
	SchemaVersion string         `json:"schema_version"`
	ThreadID      string         `json:"thread_id"`
	Messages      []mail.Message `json:"messages"`
}

type mailMessageJSONResult struct {
	SchemaVersion string       `json:"schema_version"`
	Message       mail.Message `json:"message"`
}

type mailCountJSONResult struct {
	SchemaVersion string   `json:"schema_version"`
	Recipient     string   `json:"recipient"`
	Recipients    []string `json:"recipients"`
	Total         int      `json:"total"`
	Unread        int      `json:"unread"`
}

type mailActionResult struct {
	SchemaVersion string               `json:"schema_version"`
	OK            bool                 `json:"ok"`
	Command       string               `json:"command"`
	Action        string               `json:"action"`
	ID            string               `json:"id,omitempty"`
	Message       *mailMessageSummary  `json:"message,omitempty"`
	Messages      []mailMessageSummary `json:"messages,omitempty"`
	IDs           []string             `json:"ids,omitempty"`
	Count         *int                 `json:"count,omitempty"`
	AlreadyDone   bool                 `json:"already_done,omitempty"`
	Notified      bool                 `json:"notified,omitempty"`
	// NotifyOpIDs are the ids of the operation-journal ops that record the
	// recipients' new-mail notices, one per notified or held recipient whose
	// notice was recorded (DES-O0API §8.4).
	NotifyOpIDs []string `json:"notify_op_ids,omitempty"`
	// Held and HeldReason: the notice was queued, not delivered, because
	// the seat's input box held unsent text or a dialog (ga-8xlls0).
	Held       bool   `json:"held,omitempty"`
	HeldReason string `json:"held_reason,omitempty"`
	// HeldRecipients lists the --all recipients whose wake was held, so
	// Notified (at least one wake went through) does not hide them.
	HeldRecipients []string `json:"held_recipients,omitempty"`
	DryRun         bool     `json:"dry_run,omitempty"`
	// Unreached lists configured named seats a --all broadcast did NOT reach
	// because they had no open session (ga-dwgz52).
	Unreached []string `json:"unreached,omitempty"`
	// Lost, Failed and Unconfirmed are a --all broadcast's per-recipient
	// failures (ok=false): re-send to Lost and Failed by address, check each
	// Unconfirmed ID first. Never re-run --all (ga-0ejdbv).
	// Error is set on a failure record (ok=false), in the shared failure shape.
	Error       *jsonSchemaErrorDetail     `json:"error,omitempty"`
	Lost        []string                   `json:"lost,omitempty"`
	Failed      []string                   `json:"failed,omitempty"`
	Unconfirmed []mailUnconfirmedRecipient `json:"unconfirmed,omitempty"`
}

// mailUnconfirmedRecipient names a --all recipient whose message may have
// landed as ID but could not be read back.
type mailUnconfirmedRecipient struct {
	To string `json:"to"`
	ID string `json:"id"`
}

type mailMessageSummary struct {
	ID       string `json:"id"`
	From     string `json:"from,omitempty"`
	To       string `json:"to,omitempty"`
	Subject  string `json:"subject,omitempty"`
	ThreadID string `json:"thread_id,omitempty"`
	ReplyTo  string `json:"reply_to,omitempty"`
}

type mailArchiveSelectOptions struct {
	Recipient       string
	AllRecipients   bool
	From            string
	SubjectPrefix   string
	SubjectContains string
	EmptyBody       bool
	Limit           int
	IncludeRead     bool
	DryRun          bool
	CaseInsensitive bool
}

func summarizeMailMessage(m mail.Message) mailMessageSummary {
	return mailMessageSummary{
		ID:       m.ID,
		From:     m.From,
		To:       m.To,
		Subject:  m.Subject,
		ThreadID: m.ThreadID,
		ReplyTo:  m.ReplyTo,
	}
}

// appendNotifyOp appends a notice's op id to ids, when an op recorded it.
func appendNotifyOp(ids []string, opID string) []string {
	if opID == "" {
		return ids
	}
	return append(ids, opID)
}

// mailWakeRef picks the wake-hint reference for one recipient: bead:// (the
// mail bead) for seats on the mail plane, the sender-supplied https ref for
// a cloud-wake seat whose sandbox cannot reach our Dolt (design §5.3).
func mailWakeRef(target nudgeTarget, ref, mailBeadID string) string {
	if strings.TrimSpace(target.agent.WakeTransport) == config.WakeTransportClaudeCloud && strings.TrimSpace(ref) != "" {
		return strings.TrimSpace(ref)
	}
	return notifyBeadRefPrefix + mailBeadID
}

// resolveMailWakeTarget resolves the session to wake for a stored mailbox.
// A mailbox with no rig qualifier belongs to a city-scoped seat: rig-scoped
// mailboxes are stored qualified ("qcore/barry"). From inside a rig the bare
// name also matches that rig's seat of the same name, so when it is ambiguous
// the wake retries the rooted form, which names the city seat from any cwd.
// Without this, "/barry" stored as "barry" and then failed its own wake
// (ga-mk8tp4, review finding 1).
func resolveMailWakeTarget(recipient string, resolve func(string) (nudgeTarget, error)) (nudgeTarget, error) {
	target, err := resolve(recipient)
	if errors.Is(err, session.ErrAmbiguous) && !strings.Contains(recipient, "/") {
		rooted, rootedErr := resolve(session.CityScopePrefix + recipient)
		if errors.Is(rootedErr, session.ErrSessionNotFound) {
			// No city seat by that name: the ambiguity was between rig
			// seats, and its error lists them. Keep it (ga-elylrw N1).
			// Known edge: a city seat that exists but fails to
			// materialize also reads as not-found here (the materialize
			// error wraps ErrSessionNotFound), so it reports this
			// ambiguity instead of that failure (ga-pml0rv).
			return target, err
		}
		return rooted, rootedErr
	}
	return target, err
}

func discardNudgeTargetResolver(identifier string) (nudgeTarget, error) {
	return resolveNudgeTarget(identifier, io.Discard)
}

// newMailNudgeFunc notifies a mail recipient from sender, passing the mail
// message id as the notice's cause (sendMailNotifyRecorded). Under require a
// notice the op journal cannot record is refused before the recipient
// resolves, so it materializes no configured named session's row.
func newMailNudgeFunc(sender, ref string) nudgeFunc {
	return func(recipient, messageID string) (string, error) {
		req := mailNotifyOpRequest(mailNotifyText(sender), messageID)
		target, err := resolveMailWakeTarget(recipient, func(identifier string) (nudgeTarget, error) {
			return resolveMessageOpTarget(identifier, req, io.Discard)
		})
		if errors.Is(err, errMessageOpRefused) {
			return "", mailNotifyRefusedError(messageID)
		}
		if err != nil {
			return "", err
		}
		// The mail bead is durably written before this fires; the
		// notification is a wake hint referencing it (notification plane,
		// claudemsg-bridge-design.md §4 — the [R-1] bead-ID threading rides
		// on messageID). The default session transport still renders the
		// pre-plane wake text and turns the bead:// Ref into the queued
		// nudge's delivery-time re-validation reference
		// (gastownhall/gascity#5321). A cloud-wake seat gets the
		// sender-supplied https ref instead of bead:// — its sandbox cannot
		// reach our Dolt (design §5.3).
		return sendMailNotifyRecorded(target, notify.Notification{
			Kind:      notify.KindMailArrival,
			Recipient: recipient,
			Sender:    sender,
			Ref:       mailWakeRef(target, ref, messageID),
			Urgency:   notify.UrgencyDeadline,
		})
	}
}

func newMailCmd(stdout, stderr io.Writer) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "mail",
		Short: "Send and receive messages between agents and humans",
		Long: `Send and receive messages between agents and humans.

Mail is implemented as beads with type="message". Messages have a
sender, recipient, subject, and body. Use "gc mail check --inject" in agent
hooks to deliver mail notifications into agent prompts.`,
		Args: cobra.ArbitraryArgs,
		RunE: func(_ *cobra.Command, args []string) error {
			if len(args) == 0 {
				fmt.Fprintln(stderr, "gc mail: missing subcommand (archive, check, count, delete, inbox, mark-read, mark-unread, peek, read, reply, send, thread)") //nolint:errcheck // best-effort stderr
			} else {
				fmt.Fprintf(stderr, "gc mail: unknown subcommand %q\n", args[0]) //nolint:errcheck // best-effort stderr
			}
			return errExit
		},
	}
	cmd.AddCommand(
		newMailArchiveCmd(stdout, stderr),
		newMailCheckCmd(stdout, stderr),
		newMailCountCmd(stdout, stderr),
		newMailDeleteCmd(stdout, stderr),
		newMailSendCmd(stdout, stderr),
		newMailInboxCmd(stdout, stderr),
		newMailMarkReadCmd(stdout, stderr),
		newMailMarkUnreadCmd(stdout, stderr),
		newMailPeekCmd(stdout, stderr),
		newMailReadCmd(stdout, stderr),
		newMailReplyCmd(stdout, stderr),
		newMailThreadCmd(stdout, stderr),
	)
	return cmd
}

func newMailArchiveCmd(stdout, stderr io.Writer) *cobra.Command {
	var jsonOut bool
	opts := mailArchiveSelectOptions{Limit: 100, CaseInsensitive: true}
	cmd := &cobra.Command{
		Use:   "archive <id>...",
		Short: "Archive one or more messages without reading them",
		Long: `Remove one or more message beads without displaying their contents.

Use this to dismiss messages without reading them. Each message is removed
and will no longer appear in mail check or inbox results. When multiple IDs
are passed, they are archived in input order.

For large advisory backlogs, use --to or --all-recipients with
--subject-prefix, --subject-contains, or --from to archive a bounded matching
slice without enumerating IDs by hand.`,
		Args: cobra.ArbitraryArgs,
		RunE: func(_ *cobra.Command, args []string) error {
			code := 0
			switch {
			case opts.hasSelector():
				if jsonOut {
					code = cmdMailArchiveSelectedJSON(args, opts, true, stdout, stderr)
				} else {
					code = cmdMailArchiveSelectedJSON(args, opts, false, stdout, stderr)
				}
			case jsonOut:
				code = cmdMailArchiveJSON(args, true, stdout, stderr)
			default:
				code = cmdMailArchive(args, stdout, stderr)
			}
			if code != 0 {
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit JSONL result")
	cmd.Flags().StringVar(&opts.Recipient, "to", "", "archive matching unread messages addressed to this recipient")
	cmd.Flags().BoolVar(&opts.AllRecipients, "all-recipients", false, "archive matching messages across all recipients")
	cmd.Flags().StringVar(&opts.From, "from", "", "archive matching unread messages from this exact sender")
	cmd.Flags().StringVar(&opts.SubjectPrefix, "subject-prefix", "", "archive matching unread messages whose subject starts with this text")
	cmd.Flags().StringVar(&opts.SubjectContains, "subject-contains", "", "archive matching unread messages whose subject contains this text")
	cmd.Flags().BoolVar(&opts.EmptyBody, "empty-body", false, "only archive matching messages whose body is empty")
	cmd.Flags().IntVar(&opts.Limit, "limit", opts.Limit, "maximum matching messages to archive in this run")
	cmd.Flags().BoolVar(&opts.IncludeRead, "include-read", false, "include read-but-open messages when selecting by filter")
	cmd.Flags().BoolVar(&opts.DryRun, "dry-run", false, "list matching messages without archiving them")
	return cmd
}

// cmdMailArchive is the CLI entry point for archiving a message.
func cmdMailArchive(args []string, stdout, stderr io.Writer) int {
	return cmdMailArchiveJSON(args, false, stdout, stderr)
}

func cmdMailArchiveJSON(args []string, jsonOut bool, stdout, stderr io.Writer) int {
	mp, code := openCityMailProvider(stderr, "gc mail archive")
	if mp == nil {
		return code
	}
	rec := openCityRecorder(stderr)
	return doMailArchiveJSON(mp, rec, args, jsonOut, stdout, stderr)
}

func (o mailArchiveSelectOptions) hasSelector() bool {
	return strings.TrimSpace(o.Recipient) != "" ||
		o.AllRecipients ||
		strings.TrimSpace(o.From) != "" ||
		strings.TrimSpace(o.SubjectPrefix) != "" ||
		strings.TrimSpace(o.SubjectContains) != "" ||
		o.EmptyBody ||
		o.IncludeRead ||
		o.DryRun
}

func (o mailArchiveSelectOptions) hasContentFilter() bool {
	return strings.TrimSpace(o.From) != "" ||
		strings.TrimSpace(o.SubjectPrefix) != "" ||
		strings.TrimSpace(o.SubjectContains) != ""
}

func cmdMailArchiveSelectedJSON(args []string, opts mailArchiveSelectOptions, jsonOut bool, stdout, stderr io.Writer) int {
	mp, code := openCityMailProvider(stderr, "gc mail archive")
	if mp == nil {
		return code
	}
	rec := openCityRecorder(stderr)
	return doMailArchiveSelectedJSON(mp, rec, args, opts, jsonOut, stdout, stderr)
}

// doMailArchive archives one or more message beads. For a single ID the
// behavior matches the pre-batch CLI byte-for-byte; for two or more IDs it
// delegates to mp.ArchiveMany and prints one result line per id.
func doMailArchive(mp mail.Provider, rec events.Recorder, args []string, stdout, stderr io.Writer) int {
	return doMailArchiveJSON(mp, rec, args, false, stdout, stderr)
}

func doMailArchiveSelected(mp mail.Provider, rec events.Recorder, opts mailArchiveSelectOptions, stdout, stderr io.Writer) int {
	return doMailArchiveSelectedJSON(mp, rec, nil, opts, false, stdout, stderr)
}

type archiveMatchingProvider interface {
	ArchiveCandidates(beadmail.ArchiveFilter) ([]mail.Message, error)
	ArchiveMatching(beadmail.ArchiveFilter) ([]mail.Message, []mail.ArchiveResult, error)
}

func doMailArchiveSelectedJSON(mp mail.Provider, rec events.Recorder, args []string, opts mailArchiveSelectOptions, jsonOut bool, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		fmt.Fprintln(stderr, "gc mail archive: message IDs cannot be combined with --to/--from/--subject filters") //nolint:errcheck // best-effort stderr
		return 1
	}
	opts.Recipient = strings.TrimSpace(opts.Recipient)
	if opts.Recipient != "" && opts.AllRecipients {
		fmt.Fprintln(stderr, "gc mail archive: choose either --to or --all-recipients") //nolint:errcheck // best-effort stderr
		return 1
	}
	if opts.Recipient == "" && !opts.AllRecipients {
		fmt.Fprintln(stderr, "gc mail archive: --to or --all-recipients is required when using archive filters") //nolint:errcheck // best-effort stderr
		return 1
	}
	if !opts.hasContentFilter() {
		fmt.Fprintln(stderr, "gc mail archive: use --from, --subject-prefix, or --subject-contains to avoid archiving unrelated mail") //nolint:errcheck // best-effort stderr
		return 1
	}
	if opts.Limit <= 0 {
		fmt.Fprintln(stderr, "gc mail archive: --limit must be greater than zero") //nolint:errcheck // best-effort stderr
		return 1
	}
	archiver, ok := mp.(archiveMatchingProvider)
	if !ok {
		fmt.Fprintln(stderr, "gc mail archive: filtered archive requires the beadmail provider") //nolint:errcheck // best-effort stderr
		return 1
	}
	recipients := []string(nil)
	if !opts.AllRecipients {
		recipients = []string{opts.Recipient}
	}
	filter := beadmail.ArchiveFilter{
		Recipients:      recipients,
		From:            opts.From,
		SubjectPrefix:   opts.SubjectPrefix,
		SubjectContains: opts.SubjectContains,
		EmptyBody:       opts.EmptyBody,
		IncludeRead:     opts.IncludeRead,
		CaseInsensitive: opts.CaseInsensitive,
		Limit:           opts.Limit,
	}
	if opts.DryRun {
		matches, err := archiver.ArchiveCandidates(filter)
		if err != nil {
			telemetry.RecordMailOp(context.Background(), "archive", err)
			fmt.Fprintf(stderr, "gc mail archive: %v\n", err) //nolint:errcheck // best-effort stderr
			return 1
		}
		return renderMailArchiveSelection(matches, nil, opts, jsonOut, stdout, stderr)
	}
	matches, results, err := archiver.ArchiveMatching(filter)
	if err != nil {
		telemetry.RecordMailOp(context.Background(), "archive", err)
		fmt.Fprintf(stderr, "gc mail archive: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	exit := 0
	for _, r := range results {
		switch {
		case r.Err == nil:
			telemetry.RecordMailOp(context.Background(), "archive", nil)
			rec.Record(events.Event{
				Type:    events.MailArchived,
				Actor:   eventActor(),
				Subject: r.ID,
				Payload: mailEventPayload(nil),
			})
		case errors.Is(r.Err, mail.ErrAlreadyArchived):
			// Candidate selection returns open messages, but preserve the
			// idempotent batch contract if a concurrent archive wins the race.
		default:
			telemetry.RecordMailOp(context.Background(), "archive", r.Err)
			fmt.Fprintf(stderr, "gc mail archive %s: %v\n", r.ID, r.Err) //nolint:errcheck // best-effort stderr
			exit = 1
		}
	}
	if jsonOut && exit != 0 {
		return exit
	}
	if renderExit := renderMailArchiveSelection(matches, results, opts, jsonOut, stdout, stderr); renderExit != 0 && exit == 0 {
		exit = renderExit
	}
	return exit
}

// splitMessageIDArgs splits every argument on whitespace and drops empty
// tokens. Message IDs never contain whitespace, and some shells can preserve a
// variable containing multiple IDs as one argument.
func splitMessageIDArgs(args []string) []string {
	ids := make([]string, 0, len(args))
	for _, arg := range args {
		ids = append(ids, strings.Fields(arg)...)
	}
	return ids
}

func doMailArchiveJSON(mp mail.Provider, rec events.Recorder, args []string, jsonOut bool, stdout, stderr io.Writer) int {
	args = splitMessageIDArgs(args)
	if len(args) < 1 {
		fmt.Fprintln(stderr, "gc mail archive: missing message ID") //nolint:errcheck // best-effort stderr
		return 1
	}
	if len(args) == 1 {
		if jsonOut {
			return doMailArchiveSingleJSON(mp, rec, args[0], true, stdout, stderr)
		}
		return doMailArchiveSingle(mp, rec, args[0], stdout, stderr)
	}
	if jsonOut {
		return doMailArchiveManyJSON(mp, rec, args, true, stdout, stderr)
	}
	return doMailArchiveMany(mp, rec, args, stdout, stderr)
}

func doMailArchiveSingle(mp mail.Provider, rec events.Recorder, id string, stdout, stderr io.Writer) int {
	return doMailArchiveSingleJSON(mp, rec, id, false, stdout, stderr)
}

func doMailArchiveSingleJSON(mp mail.Provider, rec events.Recorder, id string, jsonOut bool, stdout, stderr io.Writer) int {
	if err := mp.Archive(id); err != nil {
		if errors.Is(err, mail.ErrAlreadyArchived) {
			if jsonOut {
				return writeCLIJSONLineOrExit(stdout, stderr, "gc mail archive", mailActionResult{SchemaVersion: "1", OK: true, Command: "mail.archive", Action: "archive", ID: id, IDs: []string{id}, Count: intRef(0), AlreadyDone: true})
			}
			fmt.Fprintf(stdout, "Already archived %s\n", id) //nolint:errcheck // best-effort stdout
			return 0
		}
		telemetry.RecordMailOp(context.Background(), "archive", err)
		fmt.Fprintf(stderr, "gc mail archive: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	telemetry.RecordMailOp(context.Background(), "archive", nil)
	rec.Record(events.Event{
		Type:    events.MailArchived,
		Actor:   eventActor(),
		Subject: id,
		Payload: mailEventPayload(nil),
	})
	if jsonOut {
		return writeCLIJSONLineOrExit(stdout, stderr, "gc mail archive", mailActionResult{SchemaVersion: "1", OK: true, Command: "mail.archive", Action: "archive", ID: id, IDs: []string{id}, Count: intRef(1)})
	}
	fmt.Fprintf(stdout, "Archived message %s\n", id) //nolint:errcheck // best-effort stdout
	return 0
}

func doMailArchiveMany(mp mail.Provider, rec events.Recorder, ids []string, stdout, stderr io.Writer) int {
	return doMailArchiveManyJSON(mp, rec, ids, false, stdout, stderr)
}

func doMailArchiveManyJSON(mp mail.Provider, rec events.Recorder, ids []string, jsonOut bool, stdout, stderr io.Writer) int {
	results, err := mp.ArchiveMany(ids)
	if err != nil {
		telemetry.RecordMailOp(context.Background(), "archive", err)
		fmt.Fprintf(stderr, "gc mail archive: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	exit := 0
	archived := 0
	already := 0
	for _, r := range results {
		switch {
		case r.Err == nil:
			archived++
			telemetry.RecordMailOp(context.Background(), "archive", nil)
			rec.Record(events.Event{
				Type:    events.MailArchived,
				Actor:   eventActor(),
				Subject: r.ID,
				Payload: mailEventPayload(nil),
			})
			if !jsonOut {
				fmt.Fprintf(stdout, "Archived message %s\n", r.ID) //nolint:errcheck // best-effort stdout
			}
		case errors.Is(r.Err, mail.ErrAlreadyArchived):
			already++
			if !jsonOut {
				fmt.Fprintf(stdout, "Already archived %s\n", r.ID) //nolint:errcheck // best-effort stdout
			}
		default:
			telemetry.RecordMailOp(context.Background(), "archive", r.Err)
			fmt.Fprintf(stderr, "gc mail archive %s: %v\n", r.ID, r.Err) //nolint:errcheck // best-effort stderr
			exit = 1
		}
	}
	if jsonOut && exit == 0 {
		return writeCLIJSONLineOrExit(stdout, stderr, "gc mail archive", mailActionResult{SchemaVersion: "1", OK: true, Command: "mail.archive", Action: "archive", IDs: ids, Count: intRef(archived), AlreadyDone: already == len(ids)})
	}
	return exit
}

func renderMailArchiveSelection(matches []mail.Message, results []mail.ArchiveResult, opts mailArchiveSelectOptions, jsonOut bool, stdout, stderr io.Writer) int {
	ids := make([]string, 0, len(matches))
	summaries := make([]mailMessageSummary, 0, len(matches))
	for _, msg := range matches {
		ids = append(ids, msg.ID)
		summaries = append(summaries, summarizeMailMessage(msg))
	}
	if opts.DryRun {
		if jsonOut {
			return writeCLIJSONLineOrExit(stdout, stderr, "gc mail archive", mailActionResult{SchemaVersion: "1", OK: true, Command: "mail.archive", Action: "archive", IDs: ids, Messages: summaries, Count: intRef(len(matches)), DryRun: true})
		}
		if len(matches) == 0 {
			fmt.Fprintln(stdout, "No matching messages") //nolint:errcheck // best-effort stdout
			return 0
		}
		for _, msg := range matches {
			fmt.Fprintf(stdout, "Would archive message %s\t%s\n", msg.ID, msg.Subject) //nolint:errcheck // best-effort stdout
		}
		return 0
	}
	archived := 0
	already := 0
	for _, r := range results {
		switch {
		case r.Err == nil:
			archived++
			if !jsonOut {
				fmt.Fprintf(stdout, "Archived message %s\n", r.ID) //nolint:errcheck // best-effort stdout
			}
		case errors.Is(r.Err, mail.ErrAlreadyArchived):
			already++
			if !jsonOut {
				fmt.Fprintf(stdout, "Already archived %s\n", r.ID) //nolint:errcheck // best-effort stdout
			}
		}
	}
	if len(matches) == 0 && !jsonOut {
		fmt.Fprintln(stdout, "No matching messages") //nolint:errcheck // best-effort stdout
	}
	if jsonOut {
		return writeCLIJSONLineOrExit(stdout, stderr, "gc mail archive", mailActionResult{SchemaVersion: "1", OK: true, Command: "mail.archive", Action: "archive", IDs: ids, Messages: summaries, Count: intRef(archived), AlreadyDone: already == len(results) && len(results) > 0})
	}
	return 0
}

func newMailCheckCmd(stdout, stderr io.Writer) *cobra.Command {
	var inject bool
	var hookFormat string
	cmd := &cobra.Command{
		Use:   "check [session]",
		Short: "Check for unread mail (use --inject for hook output)",
		Long: `Check for unread mail addressed to a session alias or mailbox.

Without --inject: prints the count and exits 0 if mail exists, 1 if
empty. With --inject: outputs a <system-reminder> block suitable for
hook injection (always exits 0). The recipient defaults to $GC_SESSION_ID,
$GC_ALIAS, $GC_AGENT, or "human".`,
		Example: `  gc mail check
  gc mail check --inject
  gc mail check mayor`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if cmdMailCheckWithFormat(args, inject, hookFormat, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&inject, "inject", false, "output <system-reminder> block for hook injection")
	cmd.Flags().StringVar(&hookFormat, "hook-format", "", "format hook output for a provider")
	return cmd
}

func cmdMailCheckWithFormat(args []string, inject bool, hookFormat string, stdout, stderr io.Writer) int {
	// One composed city-config load for the whole invocation: the suspension
	// check, the mail provider, the target resolution and every store open each
	// loaded it again (see invocationConfigMemo).
	defer beginInvocationConfigMemo()()
	// --inject writes a <system-reminder> straight into a provider's system
	// prompt. With no recipient argument the mailbox falls back through
	// GC_SESSION_ID/GC_ALIAS/GC_AGENT to "human"
	// (defaultMailIdentityCandidates), so an unmanaged session — a human who
	// opened a provider in a directory gc staged overlays into — would have the
	// operator's own inbox injected as an instruction and act on it instead of
	// answering the human. Naming a mailbox is a deliberate request and is
	// still served; the plain non-inject form is untouched (#5304).
	if inject && len(args) == 0 && !hookHasManagedIdentity() {
		return 0
	}
	cityPath, cityPathErr := resolveCity()
	configLoaded := false
	if cityPathErr == nil {
		cfg, err := loadCityConfig(cityPath, stderr)
		if err == nil && citySuspended(cfg) {
			if inject {
				return 0
			}
			fmt.Fprintln(stderr, "gc mail check: city is suspended") //nolint:errcheck // best-effort stderr
			return 1
		}
		configLoaded = err == nil
	}
	if cityPathErr != nil {
		return doMailCheckFallback(args, inject, hookFormat, stdout, stderr)
	}
	c, reason := mailCheckClient(cityPath, inject)
	// An injecting check reads the mailbox in process whatever the controller
	// says (routeMailCheck), and any check without a controller does. Its config
	// load above ran the builtin readiness pass the routing read needs, so
	// resolve the routes alongside the mail provider's store open
	// (prewarmCLIStorageRoutes).
	if configLoaded && (inject || c == nil) {
		defer prewarmCLIStorageRoutes(cityPath)()
	}
	return routeMailCheck(cityPath, args, inject, hookFormat, c, reason, stdout, stderr)
}

// mailCheckAPIClient returns (client, "") when the API path is available,
// or (nil, reason) when the caller should fall back. Indirected through a
// var so tests inject a client pointed at httptest.Server or force a
// specific fallback reason without spinning up a real controller.
var mailCheckAPIClient = func(cityPath string) (*api.Client, string) {
	if c := apiClient(cityPath); c != nil {
		return c, ""
	}
	return nil, apiClientFallbackReason(cityPath)
}

// mailInjectProbeClient resolves the client an injecting check probes for a
// degraded-read notice before it reads the mailbox in process
// (routeMailCheck): a standalone controller's [api] endpoint only
// (standaloneAPIClient). In a supervisor-hosted city that probe would be a
// supervisor inbox listing on every agent prompt, about half a second ahead of
// the same read done locally, so there the hook reads the mailbox directly.
// Indirected through a var so tests choose the client.
var mailInjectProbeClient = standaloneAPIClient

// mailCheckClient resolves the API client a `gc mail check` routes through:
// mailInjectProbeClient for an injecting check, mailCheckAPIClient for every
// other. An injecting check uses no fallback reason (routeMailCheck).
func mailCheckClient(cityPath string, inject bool) (*api.Client, string) {
	if inject {
		return mailInjectProbeClient(cityPath), ""
	}
	return mailCheckAPIClient(cityPath)
}

// Route-log reasons for API-capable mail reads that take the local path
// because only it can answer the request as the local contract requires.
const (
	// mailRouteReasonRecipientUnresolved: the target names no mailbox or
	// several (mailTargetUnresolved); the local path reports the resolver's
	// error.
	mailRouteReasonRecipientUnresolved = "recipient-unresolved"
	// mailRouteReasonClosedSession: a no-argument check from a session whose
	// own bead is closed; the local path refuses it.
	mailRouteReasonClosedSession = "closed-session"
)

// routeMailCheck dispatches non-injecting `mail check` to the supervisor API
// when a controller is up; otherwise falls back to the local mail-provider path.
// Injecting hooks probe the API for degraded-read notices, then use the local
// path because provider-backed mail may need to perform delivery side effects
// after successful injection.
//
// A plain check resolves its target the way the local path does and asks the
// supervisor about that mailbox (resolveMailAPITarget), so both routes name
// and count the same one. A target that does not resolve, or a no-argument
// check whose own session (GC_SESSION_ID) is closed, takes the local path,
// which reports the error or refuses exactly as it always has.
// Emits exactly one route=... log line per exit path (gated on GC_DEBUG).
func routeMailCheck(_ string, args []string, inject bool, hookFormat string, c *api.Client, nilReason string, stdout, stderr io.Writer) int {
	const cmdName = "mail check"
	recipient := defaultMailIdentity()
	if len(args) > 0 {
		recipient = strings.TrimSpace(args[0])
	}
	if inject {
		if c != nil {
			cr, err := c.ListMailInboxWithTimeout(recipient, "", mailInjectProbeDeadline)
			if err == nil {
				if mailListHasPartial(cr.Body) {
					logRoute(stderr, cmdName, "api", "error")
					notice := formatMailCheckPartialDegradedNotice()
					if mailListHasStoreSlowPartial(cr.Body) {
						notice = formatMailCheckDegradedNotice()
					}
					_ = writeProviderHookContextForEvent(stdout, hookFormat, "UserPromptSubmit", notice)
					return 0
				}
			} else if !api.ShouldFallbackForRead(c, err) {
				logRoute(stderr, cmdName, "api", "error")
				if api.IsStoreSlowError(err) {
					_ = writeProviderHookContextForEvent(stdout, hookFormat, "UserPromptSubmit", formatMailCheckDegradedNotice())
				}
				return 0
			}
		}
		logRoute(stderr, cmdName, "fallback", "inject-local-side-effects")
		return doMailCheckFallback(args, inject, hookFormat, stdout, stderr)
	}
	var target resolvedMailTarget
	if c != nil {
		var at mailAPITarget
		if at, nilReason = resolveMailCheckAPITarget(args); nilReason != "" {
			c = nil
		} else {
			logMailTargetUnverified(stderr, "gc mail check", at)
			target, recipient = at.target, at.identity
		}
	}
	if c != nil {
		cr, err := c.ListMailInbox(recipient, "")
		if err == nil {
			if mailListHasPartial(cr.Body) {
				logRoute(stderr, cmdName, "api", "error")
				fmt.Fprintf(stderr, "gc mail check: %s\n", mailListPartialErrorDetail(cr.Body)) //nolint:errcheck // best-effort stderr
				return 1
			}
			logRoute(stderr, cmdName, "api", "")
			return renderMailCheckFromAPI(cr, target.display, inject, hookFormat, stdout, stderr)
		}
		if !api.ShouldFallbackForRead(c, err) {
			logRoute(stderr, cmdName, "api", "error")
			fmt.Fprintf(stderr, "gc mail check: %v\n", err) //nolint:errcheck // best-effort stderr
			return 1
		}
		logRoute(stderr, cmdName, "fallback", api.FallbackReason(c, err))
	} else {
		logRoute(stderr, cmdName, "fallback", nilReason)
	}
	return doMailCheckFallback(args, inject, hookFormat, stdout, stderr)
}

// resolveMailCheckAPITarget resolves a plain `gc mail check` target for the
// API route (resolveMailAPITarget). It returns a non-empty route-log reason
// when the check must take the local path instead.
func resolveMailCheckAPITarget(args []string) (mailAPITarget, string) {
	at, ok := resolveMailAPITarget(args)
	if !ok {
		return mailAPITarget{}, mailRouteReasonRecipientUnresolved
	}
	if len(args) == 0 && refuseClosedHookSession(at.target) != nil {
		return mailAPITarget{}, mailRouteReasonClosedSession
	}
	return at, ""
}

// mailAPITarget is the mailbox an API mail read (gc mail count, plain gc mail
// check) prints and asks the supervisor about.
type mailAPITarget struct {
	// target is the mailbox the read prints: the one the local route reads,
	// or the identity as given when the city's store or config could not be
	// read to look it up.
	target resolvedMailTarget
	// identity is what the supervisor is asked about.
	identity string
	// unverified is the failure that kept the target from being looked up;
	// nil when it was.
	unverified error
}

// resolveMailAPITarget looks up the target of an API mail read the way the
// local route does (lookupMailTargetFromArgs), so both routes name and count
// the same mailbox: the supervisor is asked about the mailbox the lookup found
// (mailTargetAPIIdentity), not about the identity as typed, which it would
// resolve again by its own rules. ok is false for a target that names no
// mailbox or several; the read then takes the local path, which reports it.
// When the city's store or config cannot be read, the supervisor is asked
// about the identity as given, so a supervisor that can answer still does.
// A no-argument read then asks about the first identity candidate
// (GC_SESSION_ID when set) without telling whether its session is closed: the
// read archives nothing and does not fall back to GC_ALIAS, so it consumes no
// successor's mail.
func resolveMailAPITarget(args []string) (mailAPITarget, bool) {
	target, err := lookupMailTargetFromArgs(args)
	if err == nil {
		return mailAPITarget{target: target, identity: mailTargetAPIIdentity(target)}, true
	}
	if mailTargetUnresolved(err) {
		return mailAPITarget{}, false
	}
	identity := defaultMailIdentity()
	if len(args) > 0 {
		identity = strings.TrimSpace(args[0])
	}
	return mailAPITarget{
		target:     resolvedMailTarget{display: identity, recipients: []string{identity}},
		identity:   identity,
		unverified: err,
	}, true
}

// mailTargetAPIIdentity is the identity an API read asks the supervisor about
// for a target the CLI resolved: the session bead it resolved to, by id, which
// the supervisor reads as that session's own inbox, the mailbox the local
// route reads; otherwise its display address ("human", or a configured mailbox
// address).
func mailTargetAPIIdentity(target resolvedMailTarget) string {
	if target.session != nil {
		return target.session.ID
	}
	return target.display
}

// mailTargetUnresolved reports whether err, from a mail target lookup, is the
// resolver's answer about the target itself: it names no mailbox, several, or
// a session that conflicts with a configured named session. Any other error
// is a failure to read the city's store or config.
func mailTargetUnresolved(err error) bool {
	return errors.Is(err, session.ErrSessionNotFound) ||
		errors.Is(err, session.ErrAmbiguous) ||
		errors.Is(err, errNamedSessionConflict)
}

// logMailTargetUnverified notes under GC_DEBUG that an API mail read asks the
// supervisor about its identity as given because the local lookup failed.
func logMailTargetUnverified(stderr io.Writer, cmdName string, at mailAPITarget) {
	if at.unverified == nil || !gcDebugEnabled() {
		return
	}
	fmt.Fprintf(stderr, "%s: asking the supervisor about %q as given: looking it up locally failed: %v\n", cmdName, at.identity, at.unverified) //nolint:errcheck // best-effort stderr
}

// renderMailCheckFromAPI formats the API-sourced inbox for `gc mail check`.
// With --inject, writes the <system-reminder> block and always returns 0.
// Without --inject, returns 0 if mail exists and 1 if empty, matching the
// local fallback contract; human output is followed by the cache-age footer on
// stderr when the server's cache is behind (writeCacheAgeFooter). The count is the server's pre-paging Total,
// so a mailbox larger than one page reports every unread message.
func renderMailCheckFromAPI(cr api.CachedRead[api.MailListView], recipient string, inject bool, hookFormat string, stdout, stderr io.Writer) int {
	messages := cr.Body.Items
	if inject {
		if len(messages) > 0 {
			_ = writeProviderHookContextForEvent(stdout, hookFormat, "UserPromptSubmit", formatInjectOutput(messages))
		}
		return 0
	}
	n := max(cr.Body.Total, len(messages))
	if n == 0 {
		return 1
	}
	fmt.Fprintf(stdout, "%d unread message(s) for %s\n", n, recipient) //nolint:errcheck // best-effort stdout
	writeCacheAgeFooter(stderr, cr.AgeSeconds, cr.Refresh)
	return 0
}

func mailListHasStoreSlowPartial(view api.MailListView) bool {
	return mailPartialHasStoreSlow(view.Partial, view.PartialErrors)
}

func mailListHasPartial(view api.MailListView) bool {
	return view.Partial || len(view.PartialErrors) > 0
}

func mailListPartialErrorDetail(view api.MailListView) string {
	return mailPartialErrorDetail(view.PartialErrors, "partial mail read failed")
}

func mailCountHasPartial(view api.MailCountView) bool {
	return view.Partial || len(view.PartialErrors) > 0
}

func mailCountPartialErrorDetail(view api.MailCountView) string {
	return mailPartialErrorDetail(view.PartialErrors, "partial mail count failed")
}

func mailPartialHasStoreSlow(partial bool, partialErrors []string) bool {
	if !partial {
		return false
	}
	for _, msg := range partialErrors {
		if strings.Contains(msg, api.StoreSlowErrorCode+":") || strings.HasPrefix(msg, api.StoreSlowErrorCode) {
			return true
		}
	}
	return false
}

func mailPartialErrorDetail(partialErrors []string, fallback string) string {
	if len(partialErrors) == 0 {
		return fallback
	}
	return strings.Join(partialErrors, "; ")
}

func formatMailCheckDegradedNotice() string {
	return "<system-reminder>\n" + mailCheckDegradedNotice + "\n</system-reminder>\n"
}

func formatMailCheckPartialDegradedNotice() string {
	return "<system-reminder>\n" + mailCheckPartialDegradedNotice + "\n</system-reminder>\n"
}

// doMailCheckFallback is the direct-bd path for `gc mail check`.
func doMailCheckFallback(args []string, inject bool, hookFormat string, stdout, stderr io.Writer) int {
	mp, code := openCityMailProvider(stderr, "gc mail check")
	if mp == nil {
		if inject {
			return 0 // --inject always exits 0
		}
		return code
	}

	target, ok := resolveMailTargetFromArgs(args, stderr, "gc mail check")
	if !ok {
		if inject {
			return 0
		}
		return 1
	}
	if len(args) == 0 {
		if err := refuseClosedHookSession(target); err != nil {
			fmt.Fprintf(stderr, "gc mail check: %v; not reading its mailbox\n", err) //nolint:errcheck // best-effort stderr
			if inject {
				return 0
			}
			return 1
		}
	}

	return doMailCheckTargetWithFormat(mp, target, inject, hookFormat, stdout, stderr)
}

// doMailCheck checks for unread messages. Without --inject, prints the count
// and returns 0 if mail exists, 1 if empty. With --inject, outputs a
// <system-reminder> block for hook injection and always returns 0.
func doMailCheck(mp mail.Provider, recipient string, inject bool, stdout, stderr io.Writer) int {
	return doMailCheckTarget(mp, resolvedMailTarget{display: recipient, recipients: []string{recipient}}, inject, stdout, stderr)
}

func doMailCheckTarget(mp mail.Provider, target resolvedMailTarget, inject bool, stdout, stderr io.Writer) int {
	return doMailCheckTargetWithFormat(mp, target, inject, "", stdout, stderr)
}

// sessionInboxForTarget reads the mailbox of a target resolved from its own
// session bead in one listing, when mp can; ok is false for any other target or
// provider. Every self-read — mail check, its injection, SessionStart mail and
// mail inbox — answers from this one inbox definition, so they agree.
func sessionInboxForTarget(mp any, target resolvedMailTarget) (inbox *beadmail.Inbox, ok bool, err error) {
	reader, reads := mp.(beadmail.SessionInboxReader)
	if !reads || target.session == nil {
		return nil, false, nil
	}
	inbox, err = reader.InboxForSession(*target.session)
	if err != nil {
		return nil, true, err
	}
	return inbox, true, nil
}

// unreadMailForTarget returns the target's unread mail, oldest first. A target
// resolved from its own session bead is read as one inbox (sessionInboxForTarget),
// returned as the inbox the mail came from; any other target is read through
// collectUnreadMailMessages (one batch read when the provider can, else
// recipient by recipient), and the inbox is nil.
func unreadMailForTarget(mp mail.Provider, target resolvedMailTarget) ([]mail.Message, *beadmail.Inbox, error) {
	inbox, ok, err := sessionInboxForTarget(mp, target)
	if ok {
		if err != nil {
			return nil, nil, err
		}
		return inbox.Unread(), inbox, nil
	}
	messages, err := collectUnreadMailMessages(mp, mp.Check, target.recipients)
	return messages, nil, err
}

func doMailCheckTargetWithFormat(mp mail.Provider, target resolvedMailTarget, inject bool, hookFormat string, stdout, stderr io.Writer) int {
	messages, inbox, err := unreadMailForTarget(mp, target)
	if err != nil {
		if inject {
			fmt.Fprintf(stderr, "gc mail check: %v\n", err) //nolint:errcheck // best-effort stderr
			return 0                                        // --inject always exits 0
		}
		fmt.Fprintf(stderr, "gc mail check: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}

	if inject {
		if len(messages) > 0 {
			if err := writeProviderHookContextForEvent(stdout, hookFormat, "UserPromptSubmit", formatInjectOutput(messages)); err != nil {
				fmt.Fprintf(stderr, "gc mail check: writing hook output: %v\n", err) //nolint:errcheck // best-effort stderr
				return 0
			}
			// Archive the SAME messages that were injected: select the same
			// window formatInjectOutput displays so the archived set matches
			// (a priority:1 handoff that floats into the window is injected
			// AND archived, never injected-but-not-archived) — unless the
			// managing gc hook run would discard this output before the
			// archive finished.
			archiveInjectedAutoHandoffMessagesFrom("gc mail check", mp, inbox, selectMailInjectWindow(messages), stderr)
		}
		return 0 // --inject always exits 0
	}

	// Non-inject mode: print count, return 0 if mail, 1 if empty.
	if len(messages) == 0 {
		return 1
	}
	fmt.Fprintf(stdout, "%d unread message(s) for %s\n", len(messages), target.display) //nolint:errcheck // best-effort stdout
	return 0
}

type injectedAutoHandoffArchiver interface {
	ArchiveInjectedAutoHandoffs([]string) error
}

// inboxAutoHandoffArchiver is the optional capability of archiving injected
// auto-handoff mail from the rows an inbox read already holds
// (beadmail.Provider.ArchiveInjectedAutoHandoffsFromInbox).
type inboxAutoHandoffArchiver interface {
	ArchiveInjectedAutoHandoffsFromInbox(inbox *beadmail.Inbox, ids []string, mayLabel func() bool) error
}

// archiveInjectedAutoHandoffMessagesFrom archives the injected auto-handoff
// messages, unless the managing gc hook run would discard the hook's output
// before the archive finished (hookDeadlineAllowsArchive). Given the inbox
// they were read from, a provider that can archives from its rows without
// reading them again, and only the auto-handoff mail among messages is
// archived — or, past the deadline, reported as skipped. Without the inbox,
// which of messages are auto-handoff mail is not known until the provider
// reads them, so the deadline is checked for any of them.
func archiveInjectedAutoHandoffMessagesFrom(cmdName string, mp mail.Provider, inbox *beadmail.Inbox, messages []mail.Message, stderr io.Writer) {
	ids := make([]string, 0, len(messages))
	for _, msg := range messages {
		ids = append(ids, msg.ID)
	}
	var archive func() error
	what := "any injected auto-handoff mail"
	if archiver, ok := mp.(inboxAutoHandoffArchiver); ok && inbox != nil {
		ids = inbox.InjectedAutoHandoffIDs(ids)
		what = fmt.Sprintf("%d injected auto-handoff message(s)", len(ids))
		// The deadline is asked again before each label write, which follows
		// the destructive close and adds nothing to a closed handoff.
		archive = func() error {
			return archiver.ArchiveInjectedAutoHandoffsFromInbox(inbox, ids, hookDeadlineStillLeavesTime)
		}
	} else if archiver, ok := mp.(injectedAutoHandoffArchiver); ok {
		archive = func() error { return archiver.ArchiveInjectedAutoHandoffs(ids) }
	}
	if archive == nil || len(ids) == 0 {
		return
	}
	if !hookDeadlineAllowsArchive(cmdName, what, stderr) {
		return
	}
	if err := archive(); err != nil {
		fmt.Fprintf(stderr, "%s: archiving injected auto handoff mail: %v\n", cmdName, err) //nolint:errcheck // best-effort stderr
	}
}

// sortMailByPriority returns a copy of messages ordered by descending Priority
// (higher first), stable so ties keep arrival (oldest-first) order. This runs
// BEFORE the mailInjectMaxMessages clamp so a higher-priority unread message
// (e.g. a restart handoff tagged priority:1) surfaces within the injection
// window instead of being dropped by arrival order. It returns a copy so the
// caller's (possibly cached, e.g. api.CachedRead) backing slice is never
// reordered as a side effect.
//
// Safety: mail.Message.Priority has no writer for ordinary mail today —
// extractPriority parses a numeric `priority:N` label and every normal message
// is priority 0 — so on existing all-priority-0 mail SliceStable is a provable
// no-op that preserves oldest-first order. Only newly priority-tagged mail
// floats. See STAGED-mail-priority (gastownhall/gascity Phase-4
// priority-stratified inbox check).
func sortMailByPriority(messages []mail.Message) []mail.Message {
	sorted := make([]mail.Message, len(messages))
	copy(sorted, messages)
	sort.SliceStable(sorted, func(i, j int) bool {
		return sorted[i].Priority > sorted[j].Priority // higher priority first; ties keep arrival order
	})
	return sorted
}

// selectMailInjectWindow returns the at-most mailInjectMaxMessages messages
// that formatInjectOutput displays. Any caller archiving "the injected
// messages" (doMailCheckTargetWithFormat, sessionStartAutoHandoffInjection)
// must select the same window so the archived set never diverges from the
// displayed set (see the "Archive the SAME messages" comments at both call
// sites).
//
// It keeps sortMailByPriority's contract (higher priority first) but, within
// a priority tier, keeps the NEWEST arrivals rather than the oldest: without
// this, a backlog of stale same-priority mail permanently fills the
// mailInjectMaxMessages window and a newly arrived message is never surfaced
// (gastownhall/gascity ga-18f84o). The returned window is re-sorted ascending
// by CreatedAt so the rendered block still reads oldest-to-newest.
func selectMailInjectWindow(messages []mail.Message) []mail.Message {
	windowed := sortMailByPriority(messages)
	if len(windowed) > mailInjectMaxMessages {
		sort.SliceStable(windowed, func(i, j int) bool {
			if windowed[i].Priority != windowed[j].Priority {
				return windowed[i].Priority > windowed[j].Priority
			}
			return windowed[i].CreatedAt.After(windowed[j].CreatedAt)
		})
		windowed = windowed[:mailInjectMaxMessages]
	}
	sort.SliceStable(windowed, func(i, j int) bool {
		return windowed[i].CreatedAt.Before(windowed[j].CreatedAt)
	})
	return windowed
}

// formatInjectOutput formats messages as a <system-reminder> block for
// injection into an agent's prompt via a UserPromptSubmit hook. It selects the
// display window via selectMailInjectWindow so both inject render paths
// (renderMailCheckFromAPI and doMailCheckTargetWithFormat) surface higher-
// priority, then most-recent, unread mail first.
func formatInjectOutput(messages []mail.Message) string {
	windowed := selectMailInjectWindow(messages)
	var sb strings.Builder
	sb.WriteString("<system-reminder>\n")
	fmt.Fprintf(&sb, "You have %d unread message(s).\n\n", len(messages))
	if len(windowed) < len(messages) {
		fmt.Fprintf(&sb, "Showing the %d most recent message(s) here; run 'gc mail inbox' for the full list.\n\n", len(windowed))
	}
	for _, m := range windowed {
		// Sanitize attacker-controllable fields (sender identity, subject,
		// body) before interpolating into the <system-reminder> block.
		// Without this, a sender can inject </system-reminder> sequences
		// and break out of the reminder. See gastownhall/gascity#2195.
		from := extmsg.SanitizeForSystemReminder(m.From)
		rawSubject, subjectTruncated := mailInjectSubjectPreview(m.Subject)
		subject := extmsg.SanitizeForSystemReminder(rawSubject)
		rawBody, bodyTruncated := mailInjectBodyPreview(m.Body)
		body := extmsg.SanitizeForSystemReminder(rawBody)
		// A message with no body is not a message whose content went missing:
		// the subject IS the content. `gc mail send <to> -s "text"` and
		// POST /v0/mail with the optional body omitted both produce this shape.
		// Without the substitution it renders as "[subject]: " — a subject in
		// brackets and nothing behind the colon, which reads as lost content
		// and is what made ga-6eukj0 look like a storage bug. Substituting here
		// covers every ingress, since all of them converge on this read path.
		if body == "" {
			body, bodyTruncated = subject, subjectTruncated
		}
		if subject != "" && subject != body {
			fmt.Fprintf(&sb, "- %s from %s [%s", m.ID, from, subject)
			if subjectTruncated {
				sb.WriteString(" ... [subject truncated]")
			}
			fmt.Fprintf(&sb, "]: %s", body)
		} else {
			fmt.Fprintf(&sb, "- %s from %s: %s", m.ID, from, body)
		}
		if bodyTruncated {
			sb.WriteString(" ... [preview truncated]")
		}
		sb.WriteByte('\n')
	}
	sb.WriteString("\nRun 'gc mail read <id>' for full details, or 'gc mail inbox' to see all.\n")
	sb.WriteString("</system-reminder>\n")
	return sb.String()
}

func mailInjectSubjectPreview(subject string) (string, bool) {
	return mailInjectTextPreview(subject, mailInjectBodyPreviewSize)
}

func mailInjectBodyPreview(body string) (string, bool) {
	return mailInjectTextPreview(body, mailInjectBodyPreviewSize)
}

func mailInjectTextPreview(text string, limit int) (string, bool) {
	if limit <= 0 {
		return "", strings.TrimSpace(text) != ""
	}

	var sb strings.Builder
	scanned := 0
	pendingSpace := false
	for len(text) > 0 {
		if scanned >= mailInjectPreviewScanSize {
			return sb.String(), true
		}

		r, size := utf8.DecodeRuneInString(text)
		if scanned+size > mailInjectPreviewScanSize {
			return sb.String(), true
		}
		text = text[size:]
		scanned += size

		if unicode.IsSpace(r) || unicode.IsControl(r) {
			if sb.Len() > 0 {
				pendingSpace = true
			}
			continue
		}

		encodedLen := utf8.RuneLen(r)
		if encodedLen < 0 {
			encodedLen = len(string(r))
		}
		needed := encodedLen
		if pendingSpace && sb.Len() > 0 {
			needed++
		}
		if sb.Len()+needed > limit {
			return sb.String(), true
		}
		if pendingSpace && sb.Len() > 0 {
			sb.WriteByte(' ')
			pendingSpace = false
		}
		sb.WriteRune(r)
	}
	return sb.String(), false
}

func defaultMailIdentity() string {
	return defaultMailIdentityCandidates()[0]
}

const controllerMailIdentity = "controller"

func reservedMailSenderIdentity(identifier string) (string, bool) {
	if id := strings.TrimSpace(identifier); strings.HasPrefix(id, mail.OrderSenderPrefix) {
		return id, true
	}
	switch normalizeNamedSessionTarget(identifier) {
	case "", "human":
		return "human", true
	case controllerMailIdentity:
		return controllerMailIdentity, true
	default:
		return "", false
	}
}

// defaultMailIdentityCandidates returns ordered non-empty identity candidates
// (GC_SESSION_ID, GC_ALIAS, GC_AGENT), falling back to ["human"] when all are
// unset. Multiple candidates preserve compatibility for sessions whose concrete
// ID is unavailable while still preferring the concrete mailbox when it exists.
func defaultMailIdentityCandidates() []string {
	out := sessionMailIdentityCandidates()
	if len(out) == 0 {
		out = append(out, "human")
	}
	return out
}

// defaultMailSenderCandidates is defaultMailIdentityCandidates for a SENDER:
// after the session identities it tries the order running this process
// (order:<scope>/<name>), so an order's mail says which order sent it
// (ga-uf77nc). Reading a mailbox never uses it: an order has none.
//
// Unlike the reader's list it has NO "human" fallback: "human" is the
// operator's own address, and a process with no identity used to mail as him
// silently (ga-fi21sm). An empty list means refuse; see noMailSenderIdentity.
// An explicit --from human still sends as human.
func defaultMailSenderCandidates() []string {
	out := sessionMailIdentityCandidates()
	if order := orderMailSenderIdentity(); order != "" {
		out = append(out, order)
	}
	return out
}

// noMailSenderIdentity is the refusal for a send or reply from a process with
// neither a session identity nor an order identity and no --from.
func noMailSenderIdentity(cmdName string) string {
	return cmdName + ": no sender identity: GC_SESSION_ID, GC_ALIAS and GC_AGENT are unset and this is not an order run " +
		"(GC_ORDER_SCOPE and GC_ORDER_NAME unset); refusing to send as \"human\", the operator's own address. " +
		"Run it from a seat, or pass --from <identity> (--from human sends as the operator)"
}

// defaultMailSender is the first default sender candidate. With none it
// prints noMailSenderIdentity and returns false, before anything is written.
func defaultMailSender(stderr io.Writer, cmdName string) (string, bool) {
	candidates := defaultMailSenderCandidates()
	if len(candidates) == 0 {
		fmt.Fprintln(stderr, noMailSenderIdentity(cmdName)) //nolint:errcheck // best-effort stderr
		return "", false
	}
	return candidates[0], true
}

// mailSendUsageError reports a send with no recipient, or no body, with the
// texts the later checks used to print (missing recipient, the usage lines
// of doMailSendJSONRun and the --all path).
func mailSendUsageError(args []string, all bool, to, subject, message string, stderr io.Writer) (int, bool) {
	if all {
		if len(args) == 0 && subject == "" && message == "" {
			fmt.Fprintln(stderr, "gc mail send --all: usage: gc mail send --all <body>") //nolint:errcheck // best-effort stderr
			return 1, true
		}
		return 0, false
	}
	n := len(args)
	if to != "" {
		n++
	}
	if n == 0 && (subject != "" || message != "") {
		fmt.Fprintln(stderr, "gc mail send: missing recipient") //nolint:errcheck // best-effort stderr
		return 1, true
	}
	if n == 0 || (n < 2 && subject == "" && message == "") {
		fmt.Fprintln(stderr, "gc mail send: usage: gc mail send <to> <body>  OR  gc mail send <to> -s <subject> [-m <body>]") //nolint:errcheck // best-effort stderr
		return 1, true
	}
	return 0, false
}

// resolveExplicitMailSender checks an explicit --from against this city. A
// --from carrying a peer city's segment is accepted verbatim: only its own
// city can check that identity. A local-city qualifier strips to the bare
// form, which stays identity-checked here — the local city is the one place
// identity can and must be checked. Shared by send, reply and handoff --target
// so they accept the same --from values: upstream #4857's own-identity check
// applies to local and foreign senders alike, so a live session that reaches it
// cannot mail as "human", as another seat, or as a peer city's address
// (ga-vwlgmh); see mailSenderAuthorizedCached for who is exempt. Two paths do
// not reach it: an exec: provider whose store cannot be opened, and a send to a
// remote city (remoteMailSender, ga-4m19a6).
func resolveExplicitMailSender(roster mail.CityRoster, cityPath string, cfg *config.City, sessStore beads.Store, sender string, cache *mailIdentitySessionCache, stderr io.Writer, cmdName string) (string, bool) {
	kind, addr := roster.ResolveCityAddress(sender)
	if kind == mail.CityAddressForeign {
		if !mailSenderAuthorizedCached(cityPath, cfg, sessStore, addr, cache) {
			fmt.Fprintf(stderr, "%s: --from %q does not match this session's own identity\n", cmdName, sender) //nolint:errcheck // best-effort stderr
			return "", false
		}
		return addr, true
	}
	if kind == mail.CityAddressLocal {
		sender = addr
	}
	resolved, err := resolveMailIdentityWithConfigCached(cityPath, cfg, sessStore, sender, cache)
	if err != nil {
		fmt.Fprintf(stderr, "%s: invalid sender %q: %v\n", cmdName, sender, err) //nolint:errcheck // best-effort stderr
		return "", false
	}
	// A session may claim only its own identity, "human" included (#4070,
	// upstream #4857).
	if !mailSenderAuthorizedCached(cityPath, cfg, sessStore, resolved, cache) {
		fmt.Fprintf(stderr, "%s: --from %q does not match this session's own identity\n", cmdName, sender) //nolint:errcheck // best-effort stderr
		return "", false
	}
	return resolved, true
}

// orderMailSenderIdentity is order:<GC_ORDER_SCOPE>/<GC_ORDER_NAME> when this
// process is an order run, else "".
func orderMailSenderIdentity() string {
	scope := strings.TrimSpace(os.Getenv(orders.ExecOrderScopeEnv))
	name := strings.TrimSpace(os.Getenv(orders.ExecOrderNameEnv))
	if scope == "" || name == "" {
		return ""
	}
	return mail.OrderSenderPrefix + scope + "/" + name
}

// orderMailRunMetadata is the metadata that ties a message to the order run
// that sent it, or nil when sender is not this process's own order identity.
func orderMailRunMetadata(sender string) map[string]string {
	if sender == "" || sender != orderMailSenderIdentity() {
		return nil
	}
	run := strings.TrimSpace(os.Getenv(orders.ExecOrderRunEnv))
	if run == "" {
		return nil
	}
	return map[string]string{mail.FromOrderRunMetadataKey: run}
}

// sessionMailIdentityCandidates returns the ordered non-empty session
// identities (GC_SESSION_ID, GC_ALIAS, GC_AGENT) of this process.
func sessionMailIdentityCandidates() []string {
	seen := map[string]bool{}
	var out []string
	add := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] {
			return
		}
		seen[v] = true
		out = append(out, v)
	}
	add(os.Getenv("GC_SESSION_ID"))
	add(os.Getenv("GC_ALIAS"))
	add(os.Getenv("GC_AGENT"))
	return out
}

// isStorelessMailProvider reports whether the configured mail provider
// bypasses the city bead store (exec scripts and test doubles).
func isStorelessMailProvider() bool {
	v := mailProviderName()
	return strings.HasPrefix(v, "exec:") || v == "fake" || v == "fail"
}

// The mail identity/target resolver family below reads only session-class beads:
// session-ID resolution, the gc:session enumeration behind named-target matching,
// and mailbox-identity metadata. Its store parameter is therefore named sessStore
// and every caller must hand it a session-class store (cliSessionStore at a CLI
// root, cr.sessionsBeadStore().Store in the controller) — the resolvers do no
// routing of their own, so a [beads.classes.sessions] relocation reaches mail
// identity resolution exactly once, at the root that opened the store. Mail
// *messages* are a different class and travel through mail.Provider, not here.
func resolveMailIdentityCached(sessStore beads.Store, identifier string, cache *mailIdentitySessionCache) (string, error) {
	if sender, ok := reservedMailSenderIdentity(identifier); ok {
		return sender, nil
	}
	sessionID, err := resolveSessionID(sessStore, identifier)
	if err != nil {
		if errors.Is(err, session.ErrSessionNotFound) {
			if target, matched, targetErr := resolveLiveConfiguredNamedMailTargetCached(sessStore, identifier, cache); targetErr != nil {
				return "", targetErr
			} else if matched {
				return target.display, nil
			}
			if address, ok := configuredMailboxAddress(identifier); ok {
				return address, nil
			}
		}
		return "", err
	}
	address, err := session.NewStore(beads.SessionStore{Store: sessStore}).MailboxAddress(sessionID)
	if err != nil {
		return "", err
	}
	if address == "" {
		return "", fmt.Errorf("session %q has no mailbox identity", identifier)
	}
	return address, nil
}

func resolveMailIdentityWithConfig(cityPath string, cfg *config.City, sessStore beads.Store, identifier string) (string, error) {
	return resolveMailIdentityWithConfigCached(cityPath, cfg, sessStore, identifier, nil)
}

func resolveMailIdentityWithConfigCached(cityPath string, cfg *config.City, sessStore beads.Store, identifier string, cache *mailIdentitySessionCache) (string, error) {
	if sender, ok := reservedMailSenderIdentity(identifier); ok {
		return sender, nil
	}
	if sessStore != nil && cfg != nil {
		// A session bead id resolves with one Get, and the address is read off
		// the bead it returns.
		if info, ok, err := resolveExactSessionInfo(sessStore, identifier); err != nil {
			return "", err
		} else if ok {
			address := session.MailboxAddressFromInfo(info)
			if address == "" {
				return "", errNoMailboxIdentity(identifier)
			}
			return address, nil
		}
		sessionID, err := resolveSessionIDWithOptions(cityPath, cfg, sessStore, identifier, namedSessionResolveOptions{skipExactID: true})
		if err == nil {
			address, err := session.NewStore(beads.SessionStore{Store: sessStore}).MailboxAddress(sessionID)
			if err != nil {
				return "", err
			}
			if address == "" {
				return "", fmt.Errorf("session %q has no mailbox identity", identifier)
			}
			return address, nil
		}
		// A name squat (a live bead holding the configured session's name
		// without being that session, ga-lm5coj) is a RUNTIME problem. The
		// mailbox identity comes from config and does not depend on it, so
		// mail falls through to the configured address below and is stored.
		// Refusing here was the ga-isa3j4 loss: the send failed and wrote
		// nothing. The wake may still fail after the store, loudly.
		if !errors.Is(err, session.ErrSessionNotFound) {
			if refusal := mailNamedSessionSquatRefusal(cityPath, cfg, sessStore, identifier, err); refusal != nil {
				return "", refusal
			}
		}
	}
	if target, matched, targetErr := resolveLiveConfiguredNamedMailTargetCached(sessStore, identifier, cache); targetErr != nil {
		return "", targetErr
	} else if matched {
		return target.display, nil
	}
	if address, ok := configuredMailboxAddressWithConfig(cityPath, cfg, identifier); ok {
		return address, nil
	}
	return resolveMailIdentityCached(sessStore, identifier, cache)
}

// mailNamedSessionSquatRefusal returns nil when a named-session conflict may
// resolve to the configured mailbox anyway, and otherwise the error to refuse
// with. Falling through is safe only when no session bead other than the
// seat's own answers to that mailbox address: one holding the identity as its
// alias (or runtime name) lists it in its own inbox and would read the seat's
// mail (ga-isa3j4 reviews, 2026-09-23). A refusal names the bead that
// answered, which need not be the one the conflict error names.
func mailNamedSessionSquatRefusal(cityPath string, cfg *config.City, sessStore beads.Store, identifier string, err error) error {
	if !errors.Is(err, errNamedSessionConflict) || cfg == nil || sessStore == nil {
		return err
	}
	spec, ok, specErr := findNamedSessionSpecForTarget(cfg, loadedCityName(cfg, cityPath), identifier)
	if specErr != nil || !ok {
		return err
	}
	lookup, lookupErr := session.LookupConfiguredNamedSession(beads.SessionStore{Store: sessStore}, spec)
	if lookupErr != nil || !lookup.HasConflict {
		return err
	}
	answering, answered, scanErr := session.NonSeatSessionAnsweringToMailbox(beads.SessionStore{Store: sessStore}, spec, lookup.Conflict)
	if scanErr != nil {
		return fmt.Errorf("%w (and checking which sessions read mailbox %q failed: %w)", err, spec.Identity, scanErr)
	}
	if answered {
		if answering.ID != lookup.Conflict.ID {
			// The conflict's own advice is about the other bead; acting on it
			// alone leaves this reader in place (ga-lm5coj).
			return fmt.Errorf("%w; not storing: session bead %s (not %s) also answers to mailbox %q and would read it, so resolving %s alone will not unblock this send",
				err, answering.ID, lookup.Conflict.ID, spec.Identity, lookup.Conflict.ID)
		}
		return fmt.Errorf("%w; not storing: session bead %s also answers to mailbox %q and would read it", err, answering.ID, spec.Identity)
	}
	return nil
}

func resolveMailRecipientIdentity(cityPath string, cfg *config.City, sessStore beads.Store, identifier string) (string, error) {
	return resolveMailRecipientIdentityCached(cityPath, cfg, sessStore, identifier, nil)
}

func resolveMailRecipientIdentityCached(cityPath string, cfg *config.City, sessStore beads.Store, identifier string, cache *mailIdentitySessionCache) (string, error) {
	if normalized := normalizeNamedSessionTarget(identifier); normalized == "" || normalized == "human" {
		return "human", nil
	}
	roster := mailCityRosterFor(cfg, cityPath)
	switch kind, addr := roster.ResolveCityAddress(identifier); kind {
	case mail.CityAddressForeign:
		// A peer city's address is canonical as written; its identity can
		// only be checked by that city, so the session store is never
		// consulted.
		return addr, nil
	case mail.CityAddressLocal:
		// <local city>/<addr> and <addr> are one mailbox.
		identifier = addr
		if normalized := normalizeNamedSessionTarget(identifier); normalized == "" || normalized == "human" {
			return "human", nil
		}
	}
	if sessStore != nil {
		sessionID, err := session.ResolveSessionIDByExactID(beads.SessionStore{Store: sessStore}, identifier)
		if err == nil {
			return sessionID, nil
		}
		if !errors.Is(err, session.ErrSessionNotFound) {
			return "", err
		}
	}
	if address, ok, err := resolveConfiguredMailRecipientByLookup(cityPath, cfg, sessStore, identifier); err != nil {
		return "", err
	} else if ok {
		return address, nil
	}
	if target, matched, targetErr := resolveLiveConfiguredNamedMailTargetCached(sessStore, identifier, cache); targetErr != nil {
		return "", targetErr
	} else if matched {
		return target.display, nil
	}
	if normalizeNamedSessionTarget(identifier) == controllerMailIdentity {
		return "", session.ErrSessionNotFound
	}
	if mail.IsOrderSender(identifier) {
		return "", mail.OrderNoMailboxError(identifier)
	}
	resolved, err := resolveMailIdentityWithConfigCached(cityPath, cfg, sessStore, identifier, cache)
	if err != nil {
		// A slash-form recipient whose first segment names neither a local
		// scope nor a roster city refuses as unknown-city, so a stale roster
		// is never spelled "session not found". Only a not-found upgrades;
		// with no store at all the roster alone decides, since an unknown
		// city needs no lookup to be one.
		if sessStore == nil {
			if probe := mail.RefuseUnknownCity(mail.ErrUnresolvedCityProbe, identifier, roster, cfg.LocalAddressPrefixes()); !errors.Is(probe, mail.ErrUnresolvedCityProbe) {
				return "", probe
			}
		}
		return "", mail.RefuseUnknownCity(err, identifier, roster, cfg.LocalAddressPrefixes())
	}
	return resolved, nil
}

// resolveConfiguredMailRecipientByLookup resolves a bare recipient that names
// one configured named session to that session's mailbox, reading only the
// open session beads that carry the seat's identity instead of listing every
// open session bead (ga-y0hv2w). That listing costs two whole-table reads,
// and under host load it held alarm sends past their limits before anything
// was stored.
//
// It answers only where the listing below would give the same answer, and
// otherwise reports false so the caller resolves exactly as before:
//   - a qualified or rooted recipient (one containing "/") never reached the
//     listing, so it is left alone;
//   - the recipient must name a configured named session whose identity's
//     leaf is the recipient, because the listing matches by that leaf;
//   - no other configured named session, in any rig, may share the leaf: the
//     listing matches leaves across rigs and refuses such a name as
//     ambiguous, and that refusal is kept;
//   - only beads the listing would have matched by identity answer, read
//     with the listing's status and the store's default read. A seat with no
//     such bead, or a read error, falls through to the existing path;
//   - several open beads for the identity with different mailbox addresses
//     refuse, as the listing did, and the refusal names the beads.
func resolveConfiguredMailRecipientByLookup(cityPath string, cfg *config.City, sessStore beads.Store, identifier string) (string, bool, error) {
	identifier = normalizeNamedSessionTarget(identifier)
	if cfg == nil || sessStore == nil || identifier == "" || identifier == "human" || strings.Contains(identifier, "/") {
		return "", false, nil
	}
	spec, ok, err := findNamedSessionSpecForTarget(cfg, loadedCityName(cfg, cityPath), identifier)
	if err != nil || !ok {
		return "", false, nil
	}
	identity := normalizeNamedSessionTarget(spec.Identity)
	if targetBasename(identity) != identifier {
		return "", false, nil
	}
	for i := range cfg.NamedSessions {
		other := normalizeNamedSessionTarget(cfg.NamedSessions[i].QualifiedName())
		if other != identity && targetBasename(other) == identifier {
			return "", false, nil
		}
	}
	// One read of the open session beads carrying this identity, with the
	// store's default read (the one the listing used), so every decision
	// below comes from one observed result. Nothing is repaired or written.
	open, err := sessStore.List(beads.ListQuery{Metadata: map[string]string{namedSessionIdentityMetadata: identity}, Status: "open"})
	if err != nil {
		return "", false, nil
	}
	addresses, ids := openSessionMailboxes(open)
	switch {
	case len(addresses) == 0:
		return "", false, nil
	case len(addresses) > 1:
		// Delivering to one of them may store the mail where the live seat
		// does not read, so the listing's refusal is kept, naming the beads
		// and each address in the form the listing gave (rooted when bare).
		addressable := make([]string, 0, len(addresses))
		for _, address := range addresses {
			if !strings.Contains(address, "/") {
				address = session.CityScopePrefix + address
			}
			addressable = append(addressable, address)
		}
		return "", false, fmt.Errorf("%w: %q has %d open session beads with different mailbox addresses (%s); address one of: %s",
			session.ErrAmbiguous, identifier, len(ids), strings.Join(ids, ", "), strings.Join(addressable, ", "))
	case len(ids) > 1:
		fmt.Fprintf(mailRecipientWarnings, "gc mail send: warning: configured seat %q has %d open session beads (%s); all answer to mailbox %s\n", //nolint:errcheck // best-effort warning
			identifier, len(ids), strings.Join(ids, ", "), addresses[0])
	}
	return addresses[0], true, nil
}

// mailRecipientWarnings receives the recipient resolver's warnings; tests
// replace it.
var mailRecipientWarnings io.Writer = os.Stderr

// openSessionMailboxes returns the distinct mailbox addresses of the open
// session beads among bs, in order, and the distinct ids of those beads.
func openSessionMailboxes(bs []beads.Bead) (addresses, ids []string) {
	seen, seenID := map[string]bool{}, map[string]bool{}
	for _, b := range bs {
		if !session.IsSessionBeadOrRepairable(b) || b.Status != "open" || seenID[b.ID] {
			continue
		}
		seenID[b.ID] = true
		address := session.MailboxAddress(b)
		if address == "" {
			continue
		}
		if !seen[address] {
			seen[address] = true
			addresses = append(addresses, address)
		}
		ids = append(ids, b.ID)
	}
	return addresses, ids
}

func configuredMailboxAddress(identifier string) (string, bool) {
	identifier = normalizeNamedSessionTarget(identifier)
	if identifier == "" || identifier == "human" {
		return "", false
	}
	cityPath, err := resolveCity()
	if err != nil {
		return "", false
	}
	cfg, err := loadCityConfig(cityPath, io.Discard)
	if err != nil {
		return "", false
	}
	return configuredMailboxAddressWithConfig(cityPath, cfg, identifier)
}

func configuredMailboxAddressWithConfig(cityPath string, cfg *config.City, identifier string) (string, bool) {
	identifier = normalizeNamedSessionTarget(identifier)
	if identifier == "" || identifier == "human" || cfg == nil {
		return "", false
	}
	cityName := loadedCityName(cfg, cityPath)
	spec, ok, err := findNamedSessionSpecForTarget(cfg, cityName, identifier)
	if err != nil || !ok {
		return "", false
	}
	return spec.Identity, true
}

func listLiveSessionMailboxesCached(sessStore beads.Store, cache *mailIdentitySessionCache) (map[string]bool, error) {
	recipients := map[string]bool{"human": true}
	if sessStore == nil {
		return recipients, nil
	}
	all, err := listMailIdentitySessions(sessStore, cache)
	if err != nil {
		return nil, err
	}
	for _, info := range all {
		// ListAll already filters via IsSessionBeadOrRepairable.
		if info.Closed {
			continue
		}
		if address := session.MailboxAddressFromInfo(info); address != "" {
			recipients[address] = true
		}
	}
	return recipients, nil
}

type resolvedMailTarget struct {
	display    string
	recipients []string
	// session is the session bead the target resolved to, by its id or by a
	// name (mailTargetFromSessionInfo); nil when no session bead was resolved:
	// "human", a configured mailbox address, or a live configured named
	// session matched by its identity. An inbox read takes the session's
	// mailbox from it (sessionInboxForTarget) instead of expanding each
	// recipient again.
	session *session.Info
}

// mailIdentitySessionCache memoizes a single gc:session enumeration so that
// repeated identity-resolution attempts (multi-candidate retry, sender +
// recipient resolution in the same command, etc.) share the same broad scan.
// A nil cache disables memoization; the zero value memoizes on first use.
type mailIdentitySessionCache struct {
	mu      sync.Mutex
	list    []session.Info
	fetched bool
}

func ambientMailTargetConfig() (string, *config.City) {
	cityPath, err := resolveCity()
	if err != nil {
		return "", nil
	}
	cfg, err := loadCityConfig(cityPath, io.Discard)
	if err != nil {
		return cityPath, nil
	}
	return cityPath, cfg
}

// listMailIdentitySessions memoizes the open session Infos for identity
// resolution. It preserves the pre-typed cache semantics exactly: the default
// direct union with IncludeClosed implicit-false (loadOpenSessionInfos), with the
// per-loop closed filter kept in the callers.
func listMailIdentitySessions(sessStore beads.Store, cache *mailIdentitySessionCache) ([]session.Info, error) {
	if cache == nil {
		return loadOpenSessionInfos(sessStore)
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.fetched {
		return cache.list, nil
	}
	list, err := loadOpenSessionInfos(sessStore)
	if err != nil {
		return nil, err
	}
	cache.list = list
	cache.fetched = true
	return list, nil
}

func resolveLiveConfiguredNamedMailTargetCached(sessStore beads.Store, identifier string, cache *mailIdentitySessionCache) (resolvedMailTarget, bool, error) {
	identifier = normalizeNamedSessionTarget(identifier)
	if sessStore == nil || identifier == "" || identifier == "human" || strings.Contains(identifier, "/") {
		return resolvedMailTarget{}, false, nil
	}
	all, err := listMailIdentitySessions(sessStore, cache)
	if err != nil {
		return resolvedMailTarget{}, false, err
	}

	matches := make(map[string]resolvedMailTarget)
	order := make([]string, 0, 2)
	for _, info := range all {
		// ListAll already filters via IsSessionBeadOrRepairable.
		if info.Closed {
			continue
		}
		identity := namedSessionIdentityInfo(info)
		if identity == "" || targetBasename(identity) != identifier {
			continue
		}
		addresses := session.MailboxAddressesFromInfo(info)
		if len(addresses) == 0 {
			continue
		}
		display := session.MailboxAddressFromInfo(info)
		if display == "" {
			display = addresses[0]
		}
		if _, ok := matches[display]; ok {
			continue
		}
		matches[display] = resolvedMailTarget{
			display:    display,
			recipients: addresses,
		}
		order = append(order, display)
	}

	switch len(order) {
	case 0:
		return resolvedMailTarget{}, false, nil
	case 1:
		return matches[order[0]], true, nil
	default:
		// Name each candidate in a form that resolves from any cwd: a
		// city-scoped mailbox is rooted ("/barry"), a rig-scoped one is already
		// qualified (ga-mk8tp4). A bare list left the city seat unaddressable
		// from inside a rig.
		addressable := make([]string, 0, len(order))
		for _, display := range order {
			if strings.Contains(display, "/") {
				addressable = append(addressable, display)
			} else {
				addressable = append(addressable, session.CityScopePrefix+display)
			}
		}
		return resolvedMailTarget{}, true, fmt.Errorf("%w: %q matches %d live configured named sessions; address one of: %s",
			session.ErrAmbiguous, identifier, len(order), strings.Join(addressable, ", "))
	}
}

func resolveMailTargets(sessStore beads.Store, identifier string) (resolvedMailTarget, error) {
	return resolveMailTargetsCached(sessStore, identifier, nil)
}

func resolveMailTargetsWithConfig(cityPath string, cfg *config.City, sessStore beads.Store, identifier string) (resolvedMailTarget, error) {
	return resolveMailTargetsWithConfigCached(cityPath, cfg, sessStore, identifier, nil)
}

func resolveMailTargetsWithConfigCached(cityPath string, cfg *config.City, sessStore beads.Store, identifier string, cache *mailIdentitySessionCache) (resolvedMailTarget, error) {
	roster := mailCityRosterFor(cfg, cityPath)
	if normalized := normalizeNamedSessionTarget(identifier); normalized == "" || normalized == "human" {
		return resolvedMailTarget{display: "human", recipients: roster.ExpandLocalRecipients([]string{"human"})}, nil
	}
	switch kind, addr := roster.ResolveCityAddress(identifier); kind {
	case mail.CityAddressForeign:
		// Reads are open-world: a peer city's mailbox is readable with no
		// session lookup, exactly as an unresolved bare recipient is today.
		return resolvedMailTarget{display: addr, recipients: []string{addr}}, nil
	case mail.CityAddressLocal:
		identifier = addr
		if normalized := normalizeNamedSessionTarget(identifier); normalized == "" || normalized == "human" {
			return resolvedMailTarget{display: "human", recipients: roster.ExpandLocalRecipients([]string{"human"})}, nil
		}
	}
	target, err := resolveLocalMailTargetsWithConfigCached(cityPath, cfg, sessStore, identifier, cache)
	if err != nil {
		return target, mail.RefuseUnknownCity(err, identifier, roster, cfg.LocalAddressPrefixes())
	}
	// Delivery addressed to <local city>/<addr> is a read on <addr>'s inbox.
	target.recipients = roster.ExpandLocalRecipients(target.recipients)
	return target, nil
}

func resolveLocalMailTargetsWithConfigCached(cityPath string, cfg *config.City, sessStore beads.Store, identifier string, cache *mailIdentitySessionCache) (resolvedMailTarget, error) {
	if sessStore != nil && cfg != nil {
		// A session bead id resolves with one Get, and the mailbox is read off
		// the bead it returns.
		if info, ok, err := resolveExactSessionInfo(sessStore, identifier); err != nil {
			return resolvedMailTarget{}, err
		} else if ok {
			return mailTargetFromSessionInfo(info, identifier)
		}
		sessionID, err := resolveSessionIDWithOptions(cityPath, cfg, sessStore, identifier, namedSessionResolveOptions{skipExactID: true})
		if err == nil {
			return mailTargetFromSessionID(sessStore, sessionID, identifier)
		}
		if !errors.Is(err, session.ErrSessionNotFound) {
			return resolvedMailTarget{}, err
		}
	}
	return resolveMailTargetsCached(sessStore, identifier, cache)
}

func resolveMailTargetsCached(sessStore beads.Store, identifier string, cache *mailIdentitySessionCache) (resolvedMailTarget, error) {
	if normalized := normalizeNamedSessionTarget(identifier); normalized == "" || normalized == "human" {
		return resolvedMailTarget{display: "human", recipients: []string{"human"}}, nil
	}
	sessionID, err := resolveSessionID(sessStore, identifier)
	if err != nil {
		if errors.Is(err, session.ErrSessionNotFound) {
			if target, matched, targetErr := resolveLiveConfiguredNamedMailTargetCached(sessStore, identifier, cache); targetErr != nil {
				return resolvedMailTarget{}, targetErr
			} else if matched {
				return target, nil
			}
			if address, ok := configuredMailboxAddress(identifier); ok {
				return resolvedMailTarget{display: address, recipients: []string{address}}, nil
			}
		}
		return resolvedMailTarget{}, err
	}
	return mailTargetFromSessionID(sessStore, sessionID, identifier)
}

// mailTargetFromSessionID is the mailbox of the session a name resolved to:
// read off its bead (mailTargetFromSessionInfo), so an inbox read of it answers
// from its session inbox like a target resolved by id, rather than expanding
// each of its addresses through whichever session holds that address now.
func mailTargetFromSessionID(sessStore beads.Store, sessionID, identifier string) (resolvedMailTarget, error) {
	info, _, err := session.ResolveSessionRecordByExactID(beads.SessionStore{Store: sessStore}, sessionID)
	if err != nil {
		return resolvedMailTarget{}, err
	}
	return mailTargetFromSessionInfo(info, identifier)
}

func resolveMailTargetsForCommand(identifier string, stderr io.Writer, cmdName string) (resolvedMailTarget, bool) {
	target, err := lookupMailTarget(identifier)
	return target, mailTargetLookupOK(err, stderr, cmdName)
}

// resolveDefaultMailTargetsForCommand tries each default identity candidate
// against the city's bead store and returns the first that resolves
// (lookupDefaultMailTarget).
func resolveDefaultMailTargetsForCommand(stderr io.Writer, cmdName string) (resolvedMailTarget, bool) {
	target, err := lookupDefaultMailTarget()
	return target, mailTargetLookupOK(err, stderr, cmdName)
}

// mailTargetLookupOK reports whether a mail target lookup succeeded. When it
// did not, it prints the failure after the command's name, with the gc doctor
// hint openCityStore gives a store that does not open.
func mailTargetLookupOK(err error, stderr io.Writer, cmdName string) bool {
	if err == nil {
		return true
	}
	fmt.Fprintf(stderr, "%s: %v\n", cmdName, err) //nolint:errcheck // best-effort stderr
	if errors.As(err, new(mailStoreOpenError)) {
		fmt.Fprintln(stderr, "hint: run \"gc doctor\" for diagnostics") //nolint:errcheck // best-effort stderr
	}
	return false
}

// lookupMailTarget resolves identifier onto the mailbox it names, against the
// city's bead store unless the mail provider bypasses it. Its error is the
// failure the command reports.
func lookupMailTarget(identifier string) (resolvedMailTarget, error) {
	if normalized := normalizeNamedSessionTarget(identifier); normalized == "" || normalized == "human" {
		// The operator's box serves city-qualified deliveries too: mail
		// addressed to <local city>/human is a read on human's inbox.
		cityPath, cfg := ambientMailTargetConfig()
		return resolvedMailTarget{display: "human", recipients: mailCityRosterFor(cfg, cityPath).ExpandLocalRecipients([]string{"human"})}, nil
	}
	if isStorelessMailProvider() {
		return resolveRawMailTargetForStorelessProvider(identifier)
	}
	resolve, err := openMailTargetResolver()
	if err != nil {
		return resolvedMailTarget{}, err
	}
	return resolve(identifier, nil)
}

// lookupDefaultMailTarget resolves the caller's own mailbox: the first default
// identity candidate (defaultMailIdentityCandidates) that names one. A stale
// GC_ALIAS on a pool worker would otherwise block inbox access when
// GC_SESSION_ID still matches the bead via session_name.
func lookupDefaultMailTarget() (resolvedMailTarget, error) {
	candidates := defaultMailIdentityCandidates()
	if len(candidates) == 1 || isStorelessMailProvider() {
		return lookupMailTarget(candidates[0])
	}
	resolve, err := openMailTargetResolver()
	if err != nil {
		return resolvedMailTarget{}, err
	}
	// Memoize the gc:session enumeration so multi-candidate retry shares one
	// broad scan instead of issuing one per candidate (ga-q6ct Layer 2).
	cache := &mailIdentitySessionCache{}
	for _, c := range candidates {
		target, err := resolve(c, cache)
		if err == nil {
			return target, nil
		}
		if !errors.Is(err, session.ErrSessionNotFound) {
			return resolvedMailTarget{}, err
		}
	}
	return resolvedMailTarget{}, noMailIdentityError{candidates: candidates}
}

// lookupMailTargetFromArgs resolves a mail command's target: args[0] when
// given, else the caller's own mailbox.
func lookupMailTargetFromArgs(args []string) (resolvedMailTarget, error) {
	if len(args) > 0 {
		return lookupMailTarget(args[0])
	}
	return lookupDefaultMailTarget()
}

// openMailTargetResolver opens the city's bead store for mail target lookups
// as openCityStore does, returning the failure instead of printing it, and
// returns a resolver over the store's session class. The resolver shares
// cache's gc:session enumeration across calls; a nil cache disables it.
func openMailTargetResolver() (func(identifier string, cache *mailIdentitySessionCache) (resolvedMailTarget, error), error) {
	cityPath, err := resolveCity()
	if err != nil {
		return nil, err
	}
	store, err := openCityStoreAt(cityPath)
	if err != nil {
		return nil, mailStoreOpenError{err: err}
	}
	_, cfg := ambientMailTargetConfig()
	sessStore := cliSessionStore(store, cfg, cityPath)
	return func(identifier string, cache *mailIdentitySessionCache) (resolvedMailTarget, error) {
		return resolveMailTargetsWithConfigCached(cityPath, cfg, sessStore, identifier, cache)
	}, nil
}

// mailStoreOpenError is the city's bead store failing to open for a mail
// target lookup.
type mailStoreOpenError struct{ err error }

func (e mailStoreOpenError) Error() string { return e.err.Error() }

func (e mailStoreOpenError) Unwrap() error { return e.err }

// noMailIdentityError is no default identity candidate naming a mailbox. It
// matches session.ErrSessionNotFound.
type noMailIdentityError struct{ candidates []string }

func (e noMailIdentityError) Error() string {
	return fmt.Sprintf("no mail identity resolved (tried %v)", e.candidates)
}

func (noMailIdentityError) Unwrap() error { return session.ErrSessionNotFound }

func resolveDefaultMailSenderForCommand(cityPath string, cfg *config.City, sessStore beads.Store, stderr io.Writer, cmdName string) (string, bool) {
	return resolveDefaultMailSenderForCommandCached(cityPath, cfg, sessStore, stderr, cmdName, nil)
}

func resolveDefaultMailSenderForCommandCached(cityPath string, cfg *config.City, sessStore beads.Store, stderr io.Writer, cmdName string, cache *mailIdentitySessionCache) (string, bool) {
	candidates := defaultMailSenderCandidates()
	if len(candidates) == 0 {
		fmt.Fprintln(stderr, noMailSenderIdentity(cmdName)) //nolint:errcheck // best-effort stderr
		return "", false
	}
	for _, c := range candidates {
		sender, err := resolveMailIdentityWithConfigCached(cityPath, cfg, sessStore, c, cache)
		if err == nil {
			return sender, true
		}
		if !errors.Is(err, session.ErrSessionNotFound) {
			fmt.Fprintf(stderr, "%s: invalid sender %q: %v\n", cmdName, c, err) //nolint:errcheck // best-effort stderr
			return "", false
		}
	}
	fmt.Fprintf(stderr, "%s: no sender identity resolved (tried %v)\n", cmdName, candidates) //nolint:errcheck // best-effort stderr
	return "", false
}

// callerOwnMailIdentityCached resolves the calling session's own identity
// the same way the default (--from-less) sender path does
// (resolveDefaultMailSenderForCommandCached), but silently -- for callers
// that only need the identity for an authorization comparison, not to
// report a user-facing "no sender identity resolved" error.
func callerOwnMailIdentityCached(cityPath string, cfg *config.City, store beads.Store, cache *mailIdentitySessionCache) (string, bool) {
	for _, c := range defaultMailIdentityCandidates() {
		sender, err := resolveMailIdentityWithConfigCached(cityPath, cfg, store, c, cache)
		if err == nil {
			return sender, true
		}
		if !errors.Is(err, session.ErrSessionNotFound) {
			return "", false
		}
	}
	return "", false
}

// mailSenderAuthorizedCached reports whether the calling session may claim
// resolvedSender as its --from identity (#4070). Neither reserved bucket is
// exempt: "human" is the operator's identity and "controller" is a
// structured sender identity, so a live agent claiming either forges
// authority exactly as claiming a coordinator's mailbox would. A caller
// with no live-session env vars set at all (own identity resolves to
// "human": an interactive terminal user, or an exec order, whose inherited
// session identity gc removes) may claim any sender -- this keeps
// scripted "--from controller" automation such as
// examples/bd/dolt/commands/compact/run.sh working. A caller whose own env
// vars are set but don't resolve to any live session fails closed rather
// than let an unresolvable identity dodge the check.
//
// This is a guard against a session accidentally or naively claiming
// another identity, not authentication: the caller's own identity comes
// from its GC_SESSION_ID/GC_ALIAS/GC_AGENT environment, which the caller
// controls, and mail is a plain bead any store writer can create.
func mailSenderAuthorizedCached(cityPath string, cfg *config.City, store beads.Store, resolvedSender string, cache *mailIdentitySessionCache) bool {
	own, ok := callerOwnMailIdentityCached(cityPath, cfg, store, cache)
	if !ok {
		return false
	}
	if own == "human" {
		return true
	}
	return resolvedSender == own
}

func resolveMailTargetFromArgs(args []string, stderr io.Writer, cmdName string) (resolvedMailTarget, bool) {
	if len(args) > 0 {
		return resolveMailTargetsForCommand(args[0], stderr, cmdName)
	}
	return resolveDefaultMailTargetsForCommand(stderr, cmdName)
}

// resolveRawMailTargetForStorelessProvider resolves identifier for a mail
// provider that bypasses the city bead store: the session it names when the
// city has a store that knows one, else the raw target (storelessMailTarget).
func resolveRawMailTargetForStorelessProvider(identifier string) (resolvedMailTarget, error) {
	asGiven := storelessMailTarget(identifier)
	store, err := openMailTargetStore()
	if err != nil {
		if isNoCityStoreError(err) {
			return asGiven, nil
		}
		return resolvedMailTarget{}, err
	}
	if store == nil {
		return asGiven, nil
	}
	cityPath, cfg := ambientMailTargetConfig()
	roster := mailCityRosterFor(cfg, cityPath)
	lookup := identifier
	if roster.Enabled() {
		// The roster classifies before any session lookup, as the
		// store-backed resolver does: a peer city's mailbox reads
		// open-world, and <local>/<addr> is <addr>'s own inbox.
		switch kind, addr := roster.ResolveCityAddress(identifier); kind {
		case mail.CityAddressForeign:
			return resolvedMailTarget{display: addr, recipients: []string{addr}}, nil
		case mail.CityAddressLocal:
			lookup = addr
		}
	}
	target, err := resolveMailTargets(cliSessionStore(store, cfg, cityPath), lookup)
	if errors.Is(err, session.ErrSessionNotFound) {
		return asGiven, nil
	}
	if err != nil {
		return resolvedMailTarget{}, err
	}
	// A resolved local mailbox also serves its city-qualified deliveries,
	// exactly as on the store-backed read path.
	target.recipients = roster.ExpandLocalRecipients(target.recipients)
	return target, nil
}

// storelessMailTarget is the raw read target when no store can resolve the
// identifier. With a roster the read still serves city-qualified delivery:
// <local>/<addr> reads <addr>'s inbox, and a bare <addr> also reads its
// <local>/<addr> alias; a foreign or unknown form stays an open-world literal.
func storelessMailTarget(identifier string) resolvedMailTarget {
	cityPath, cfg := ambientMailTargetConfig()
	roster := mailCityRosterFor(cfg, cityPath)
	if !roster.Enabled() {
		return resolvedMailTarget{display: identifier, recipients: []string{identifier}}
	}
	kind, addr := roster.ResolveCityAddress(identifier)
	switch kind {
	case mail.CityAddressLocal:
		return resolvedMailTarget{display: addr, recipients: roster.ExpandLocalRecipients([]string{addr})}
	case mail.CityAddressForeign:
		return resolvedMailTarget{display: addr, recipients: []string{addr}}
	default:
		return resolvedMailTarget{display: identifier, recipients: roster.ExpandLocalRecipients([]string{identifier})}
	}
}

func isNoCityStoreError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "not in a city directory") || strings.Contains(msg, "not a city directory")
}

var openMailTargetStore = tryOpenCityStore

func tryOpenCityStore() (beads.Store, error) {
	cityPath, err := resolveCity()
	if err != nil {
		return nil, err
	}
	return openStoreAtForCity(cityPath, cityPath)
}

func resolveMailAddressForCommand(identifier string, stderr io.Writer, cmdName string) (string, bool) {
	target, ok := resolveMailTargetsForCommand(identifier, stderr, cmdName)
	if !ok {
		return "", false
	}
	return target.display, true
}

// collectUnreadMailMessages returns one mailbox's unread mail across all of
// its recipient addresses. A provider that can answer for several addresses at
// once is asked once: a seat has several addresses (its name, its alias, its
// session), and asking per address repeated every per-mailbox cost that many
// times on each prompt hook, the closed-session lookup among them (pl-d9lw
// item 1). fetch is the per-address read (Check or Inbox, which return the
// same unread set) for a provider that cannot, and for a single address.
func collectUnreadMailMessages(provider any, fetch func(string) ([]mail.Message, error), recipients []string) ([]mail.Message, error) {
	inboxer, ok := provider.(mail.MultiRecipientInboxer)
	if !ok || len(recipients) < 2 {
		return collectMailMessages(fetch, recipients)
	}
	// One fetch for the whole set, through the same de-duplication and
	// ordering as the per-address path.
	return collectMailMessages(func(string) ([]mail.Message, error) {
		return inboxer.InboxRecipients(recipients)
	}, recipients[:1])
}

func collectMailMessages(fetch func(string) ([]mail.Message, error), recipients []string) ([]mail.Message, error) {
	sets := make([][]mail.Message, 0, len(recipients))
	for _, recipient := range recipients {
		messages, err := fetch(recipient)
		if err != nil {
			return nil, err
		}
		sets = append(sets, messages)
	}
	return mergeMailByArrival(sets...), nil
}

// mergeMailByArrival unions message sets by id — a later copy of a message
// replaces an earlier one — ordered oldest first, ties by id.
func mergeMailByArrival(sets ...[]mail.Message) []mail.Message {
	seen := map[string]mail.Message{}
	var order []string
	for _, messages := range sets {
		for _, message := range messages {
			if _, ok := seen[message.ID]; !ok {
				order = append(order, message.ID)
			}
			seen[message.ID] = message
		}
	}
	result := make([]mail.Message, 0, len(order))
	for _, id := range order {
		result = append(result, seen[id])
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].CreatedAt.Equal(result[j].CreatedAt) {
			return result[i].ID < result[j].ID
		}
		return result[i].CreatedAt.Before(result[j].CreatedAt)
	})
	return result
}

func collectMailCounts(count func(string) (int, int, error), recipients []string) (int, int, error) {
	total := 0
	unread := 0
	for _, recipient := range recipients {
		recipientTotal, recipientUnread, err := count(recipient)
		if err != nil {
			return 0, 0, err
		}
		total += recipientTotal
		unread += recipientUnread
	}
	return total, unread, nil
}

type multiRecipientMailCounter interface {
	CountRecipients([]string) (int, int, error)
}

func newMailSendCmd(stdout, stderr io.Writer) *cobra.Command {
	var notify bool
	var noNotify bool
	var all bool
	var from string
	var to string
	var subject string
	var message string
	var ref string
	var jsonOut bool
	var dedupKey string
	cmd := &cobra.Command{
		Use:   "send [<to>] [<body>]",
		Short: "Send a message to a session alias or human",
		Long: `Send a message to a session alias or human.

Creates a message bead addressed to the recipient. The sender defaults
to $GC_SESSION_ID, $GC_ALIAS, $GC_AGENT, or, in an order run,
order:<scope>/<name>. With none of those and no --from the send is refused;
--from human sends as the operator. Use --notify to request
a recipient turn after sending. In a managed city, it can request a wake for
a non-running recipient. Unread mail alone does not request a wake.
Use --from to override the sender identity.
Use --to as an alternative to the positional <to> argument.
Use -s/--subject for the summary line and -m/--message for the body text.
Use --all to broadcast to every OPEN session (excluding sender and "human").
Configured seats with no open session get nothing; --all names them on stderr
(and in --json "unreached"). For a policy-bearing broadcast, mail those seats
by address, which materializes them.

Use --dedup <key> for repeating notifications (patrol and cooldown orders
that re-detect the same condition every run): the send is suppressed while
a previous message with the same key is still live (un-archived) in the same
mailbox, and an alias and the session behind it count as one mailbox.
Suppression exits 0. Once the recipient archives the message the stream may
alert again; senders that want a longer re-alert cadence keep their own
last-sent state. Dedup needs a provider that can query its own message
history. The built-in provider can; one that cannot sends normally and says
so on stderr, because a duplicate notification beats a dropped one.

With --context/--city-url the message is sent to a REMOTE city over the
control plane (a hardened city requires the context's grant_command). The
sender then defaults to "<local city>/<identity>" (e.g. citadel/mayor) so the
far side knows which city to answer with 'gc --context <city> mail send';
--from overrides it: a session may name only its own identity, bare or as
"<local city>/<identity>". The remote city stores an unknown sender literally, but
if it has a session whose alias equals that string (a rig named after the
sending city) the message binds to that session — do not name a rig after a
city that mails you. --all and --notify are refused for a remote city.

When [mail.crosscity] is configured, a recipient may be city-qualified:
<city>/<address>, split on the first "/". This city's own name strips to the
local form (<city>/mayor and mayor are one mailbox); a listed peer city's
address is stored canonical as written, with no local session lookup, and the
sender is stored city-qualified so a plain reply resolves back. --notify does
not cross cities: the recipient's wake belongs to its own city's mail sweep.
A peer city mapped to a town under [mail.crosscity.towns] is also checked
against that town's rendered roster (cities/<town>/agents.json, read from the
local pack cache at its pinned commit): a seat absent from the list, or a
list that cannot be read, refuses the send before anything is stored.`,
		Example: `  gc mail send mayor "Build is green"
  gc mail send mayor -s "Build is green"
  gc mail send myrig/reviewer -s "Need investigation" -m "Attach logs from the last failed run"
  gc mail send --to mayor "Build is green"
  gc mail send human "Review needed for PR #42"
  gc mail send worker "Priority task" --notify
  gc mail send --all "Status update: tests passing"
  gc mail send worker -s "disk warning" --dedup "disk-warn:hq"`,
		Args: cobra.ArbitraryArgs,
		RunE: func(_ *cobra.Command, args []string) error {
			// Notify-on-by-default for DIRECT LOCAL sends (ga-bjbaui,
			// ratified 2026-09-03): plain mail never reaches a running-but-
			// idle seat until its own next turn, which is how deadline mail
			// went unread for 67 minutes on 9/3. Broadcast (--all), remote
			// cities (which refuse --notify), and an explicit --no-notify
			// keep the old no-nudge behavior. Delivery stays wait-idle, so
			// the recipient is never interrupted mid-turn, and a "human"
			// recipient is skipped at the invocation site as before.
			if !notify && !noNotify && !all {
				if _, isRemote, _, rerr := resolveWriteTarget(); rerr == nil && !isRemote {
					notify = defaultMailSendNotify(mailSendRecipientIsForeign(args, to))
				}
			}
			// exitForCode, not errExit: the read-after-write verdicts
			// (5 lost, 6 unconfirmed) must reach the shell (ga-0ejdbv).
			return exitForCode(mailSendRunner(args, notify, all, from, to, subject, message, dedupKey, ref, jsonOut, stdout, stderr))
		},
	}
	cmd.Flags().BoolVar(&notify, "notify", false, "request a recipient turn (including a managed wake if not running), even with earlier unread mail (the default for direct local sends; see --no-notify)")
	cmd.Flags().BoolVar(&notify, "nudge", false, "alias for --notify")
	_ = cmd.Flags().MarkHidden("nudge")
	cmd.Flags().BoolVar(&noNotify, "no-notify", false, "suppress the default recipient nudge for a direct local send")
	cmd.Flags().BoolVar(&all, "all", false, "broadcast to every open session (excludes sender and human); names configured seats it could not reach")
	cmd.Flags().StringVar(&from, "from", "", "sender identity (default: $GC_SESSION_ID, $GC_ALIAS, $GC_AGENT, or the order run; refused when none)")
	cmd.Flags().StringVar(&to, "to", "", "recipient address (alternative to positional argument)")
	cmd.Flags().StringVarP(&subject, "subject", "s", "", "message subject line")
	cmd.Flags().StringVarP(&message, "message", "m", "", "message body text")
	cmd.Flags().StringVar(&ref, "ref", "", "https URL (GitHub) where the actionable content lives — required when the notified recipient is a cloud-wake seat; its wake hint points here instead of the mail bead")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit JSONL result")
	cmd.Flags().StringVar(&dedupKey, "dedup", "", "suppress the send while a live message with this dedup key is in the same mailbox (provider permitting)")
	cmd.MarkFlagsMutuallyExclusive("to", "all")
	cmd.MarkFlagsMutuallyExclusive("dedup", "all")
	return cmd
}

func newMailInboxCmd(stdout, stderr io.Writer) *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "inbox [session]",
		Short: "List unread messages (defaults to your inbox)",
		Long: `List all unread messages for a session alias or human.

Shows message ID, sender, subject, and body in a table. The recipient defaults
to $GC_SESSION_ID, $GC_ALIAS, $GC_AGENT, or "human". Pass a session alias to view another inbox.

With --context/--city-url the inbox is read from a REMOTE city; with no
argument it lists mail addressed to this client's remote identity
("<local city>/<identity>") — where a far-side 'gc mail reply' lands.`,
		Args: cobra.ArbitraryArgs,
		RunE: func(_ *cobra.Command, args []string) error {
			if cmdMailInboxWithJSON(args, jsonOut, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit JSON result")
	return cmd
}

func newMailReadCmd(stdout, stderr io.Writer) *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "read <id>",
		Short: "Read a message and mark it as read",
		Long: `Display a message and mark it as read.

Shows the full message details (ID, sender, recipient, subject, date, body).
The message stays in the store — use "gc mail archive" to remove it.`,
		Args: cobra.ArbitraryArgs,
		RunE: func(_ *cobra.Command, args []string) error {
			if cmdMailReadWithJSON(args, jsonOut, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit JSON result")
	return cmd
}

func newMailPeekCmd(stdout, stderr io.Writer) *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "peek <id>",
		Short: "Show a message without marking it as read",
		Long: `Display a message without marking it as read.

Same output as "gc mail read" but does not change the message's read status.
The message will continue to appear in inbox results.`,
		Args: cobra.ArbitraryArgs,
		RunE: func(_ *cobra.Command, args []string) error {
			if cmdMailPeekWithJSON(args, jsonOut, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit JSON result")
	return cmd
}

func newMailReplyCmd(stdout, stderr io.Writer) *cobra.Command {
	var subject string
	var message string
	var from string
	var notify bool
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "reply <id> [-s subject] [-m body]",
		Short: "Reply to a message",
		Long: `Reply to a message. The reply is addressed to the original sender.

Inherits the thread ID from the original message for conversation tracking.
Use --notify to request a recipient turn after replying. In a managed city,
it can request a wake for a non-running recipient.
Unread mail alone does not request a wake.
Use -s/--subject for the reply subject and -m/--message for the reply body.
The sender defaults as for gc mail send; with no identity the reply is
refused. --from overrides it: a session may name only its own identity, and
--from human replies as the operator from a terminal with no session identity.

With --context/--city-url the reply is sent inside a REMOTE city (the reply
is addressed by that city to the original sender); the sender is
"<local city>/<identity>" and --notify is refused.`,
		Args: cobra.ArbitraryArgs,
		RunE: func(_ *cobra.Command, args []string) error {
			code := 0
			switch {
			case from != "":
				code = cmdMailReplyFromJSON(args, from, subject, message, notify, jsonOut, stdout, stderr)
			case jsonOut:
				code = mailReplyJSONRunner(args, subject, message, notify, true, stdout, stderr)
			default:
				code = mailReplyRunner(args, subject, message, notify, stdout, stderr)
			}
			return exitForCode(code)
		},
	}
	cmd.Flags().StringVarP(&subject, "subject", "s", "", "reply subject line")
	cmd.Flags().StringVarP(&message, "message", "m", "", "reply body text")
	cmd.Flags().StringVar(&from, "from", "", "sender identity (default: as gc mail send; refused when none)")
	cmd.Flags().BoolVar(&notify, "notify", false, "request a recipient turn (including a managed wake if not running), even with earlier unread mail")
	cmd.Flags().BoolVar(&notify, "nudge", false, "alias for --notify")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit JSONL result")
	_ = cmd.Flags().MarkHidden("nudge")
	return cmd
}

func newMailMarkReadCmd(stdout, stderr io.Writer) *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "mark-read <id>...",
		Short: "Mark one or more messages as read",
		Long: `Mark one or more messages as read without displaying them. They will no
longer appear in inbox results. When multiple IDs are passed (as separate
arguments, or as one whitespace-separated argument such as an unsplit "$IDS"),
each is marked in input order; a failure on one is reported and the rest are
still marked.

With --context/--city-url the messages are marked read in a REMOTE city (the
ids are that city's message ids). There is no remote mark-unread yet; the
hub's POST /v0/city/{city}/mail/{id}/mark-unread endpoint can reverse it.`,
		Args: cobra.ArbitraryArgs,
		RunE: func(_ *cobra.Command, args []string) error {
			code := 0
			if jsonOut {
				code = cmdMailMarkReadJSON(args, true, stdout, stderr)
			} else {
				code = cmdMailMarkRead(args, stdout, stderr)
			}
			if code != 0 {
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit JSONL result")
	return cmd
}

func newMailMarkUnreadCmd(stdout, stderr io.Writer) *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "mark-unread <id>...",
		Short: "Mark one or more messages as unread",
		Long:  `Mark one or more messages as unread, taking IDs like mark-read. They will appear again in inbox results.`,
		Args:  cobra.ArbitraryArgs,
		RunE: func(_ *cobra.Command, args []string) error {
			code := 0
			if jsonOut {
				code = cmdMailMarkUnreadJSON(args, true, stdout, stderr)
			} else {
				code = cmdMailMarkUnread(args, stdout, stderr)
			}
			if code != 0 {
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit JSONL result")
	return cmd
}

func newMailDeleteCmd(stdout, stderr io.Writer) *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "delete <id>...",
		Short: "Delete one or more messages (closes the beads)",
		Long: `Delete one or more messages by closing the beads. Same effect as archive
but with different user intent. When multiple IDs are passed, they are
deleted in a single batch round-trip.`,
		Args: cobra.ArbitraryArgs,
		RunE: func(_ *cobra.Command, args []string) error {
			code := 0
			if jsonOut {
				code = cmdMailDeleteJSON(args, true, stdout, stderr)
			} else {
				code = cmdMailDelete(args, stdout, stderr)
			}
			if code != 0 {
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit JSONL result")
	return cmd
}

func newMailThreadCmd(stdout, stderr io.Writer) *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "thread <id>",
		Short: "List all messages in a thread",
		Long:  `Show all messages sharing a thread ID or message ID, ordered by time.`,
		Args:  cobra.ArbitraryArgs,
		RunE: func(_ *cobra.Command, args []string) error {
			if cmdMailThreadWithJSON(args, jsonOut, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit JSON result")
	return cmd
}

func newMailCountCmd(stdout, stderr io.Writer) *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "count [session]",
		Short: "Show total/unread message count",
		Long: `Show total and unread message counts for a session alias or human.
The recipient defaults to $GC_SESSION_ID, $GC_ALIAS, $GC_AGENT, or "human".`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if cmdMailCountWithJSON(args, jsonOut, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit JSON result")
	return cmd
}

// cmdMailSend is the CLI entry point for sending mail. It opens the provider,
// resolves session mailbox identities, and delegates to doMailSend.
// The to parameter is the --to flag value (empty if not set).
//
//nolint:unparam // test-facing compat shim: parameters mirror cmdMailSendJSONRef even where every current caller passes the default
func cmdMailSend(args []string, notify bool, all bool, from string, to string, subject string, message string, stdout, stderr io.Writer) int {
	return cmdMailSendJSON(args, notify, all, from, to, subject, message, "", false, stdout, stderr)
}

// cmdMailSendJSON is cmdMailSend with the dedup key and JSON-output controls
// exposed. A non-empty dedupKey routes the send through the provider's
// [mail.DedupSender] capability so a repeating notifier keeps at most one live
// copy; an empty dedupKey sends unconditionally.
//
//nolint:unparam // test-facing compat shim: parameters mirror cmdMailSendJSONFull even where every current caller passes the default
func cmdMailSendJSON(args []string, notify bool, all bool, from string, to string, subject string, message string, dedupKey string, jsonOut bool, stdout, stderr io.Writer) int {
	return cmdMailSendJSONFull(args, notify, all, from, to, subject, message, dedupKey, "", jsonOut, stdout, stderr)
}

// cmdMailSendJSONRef is cmdMailSendJSON plus the sender-supplied reachable
// ref for cloud-wake recipients (claudemsg-bridge-design.md §5.3, ga-bjbaui
// stage 5). ref is optional unless a notified recipient's seat selects
// wake_transport=claude-cloud, in which case the send is refused UP FRONT
// (before any bead is written) when the ref is missing or not reachable
// from a cloud sandbox.
func cmdMailSendJSONRef(args []string, notify bool, all bool, from string, to string, subject string, message string, ref string, jsonOut bool, stdout, stderr io.Writer) int {
	return cmdMailSendJSONFull(args, notify, all, from, to, subject, message, "", ref, jsonOut, stdout, stderr)
}

// cmdMailSendJSONFull is the one send body: dedupKey (upstream #6306) and the
// cloud-wake ref (ga-bjbaui stage 5) together.
func cmdMailSendJSONFull(args []string, notify bool, all bool, from string, to string, subject string, message string, dedupKey string, ref string, jsonOut bool, stdout, stderr io.Writer) int {
	if strings.TrimSpace(ref) != "" && !claudecloud.ReachableRef(ref) {
		fmt.Fprintf(stderr, "gc mail send: --ref %q is not a cloud-reachable https URL (allowed hosts: GitHub); see claudemsg-bridge-design.md §5.3\n", ref) //nolint:errcheck // best-effort stderr
		return 1
	}
	// Remote city: forward the mutation over the control plane before any local
	// provider/store work (mirrors gc sling). A "no city discoverable" error is
	// deferred to the local path so it reports exactly as before; a genuine
	// resolution error (bad --context, remote client build failure) fails now,
	// non-fallbackably (gate G1).
	if remoteC, isRemote, remoteTgt, rerr := resolveWriteTarget(); rerr != nil && !isCityDiscoveryNotFound(rerr) {
		fmt.Fprintf(stderr, "gc mail send: %v\n", rerr) //nolint:errcheck // best-effort stderr
		return 1
	} else if isRemote {
		return cmdMailSendRemote(remoteC, remoteTgt, args, notify, all, from, to, subject, message, dedupKey, jsonOut, stdout, stderr)
	}
	// A malformed call is a usage error whoever runs it: report it before the
	// sender check below can refuse for want of an identity (ga-fi21sm).
	if code, bad := mailSendUsageError(args, all, to, subject, message, stderr); bad {
		return code
	}
	mp, code := openCityMailProvider(stderr, "gc mail send")
	if mp == nil {
		return code
	}

	var (
		store           beads.Store
		validRecipients map[string]bool
		cfg             *config.City
	)
	cityPath, err := resolveCity()
	if err == nil {
		cfg, _ = loadCityConfig(cityPath, stderr)
		store, err = openStoreAtForCity(cityPath, cityPath)
	}
	// Narrower than isStorelessMailProvider: exec: providers can legitimately
	// run without a city store, but fake/fail still require one for alias
	// resolution in tests. Do not unify with isStorelessMailProvider.
	if err != nil && !strings.HasPrefix(mailProviderName(), "exec:") {
		fmt.Fprintf(stderr, "gc mail send: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	// Every read below is session-class (live-mailbox enumeration, sender and
	// recipient identity), so route once here; the resolvers take the routed
	// store. store itself stays the work store for the nudge path.
	var sessStore beads.Store
	if store != nil {
		sessStore = cliSessionStore(store, cfg, cityPath)
	}
	// Memoize the gc:session enumeration so identity resolution (sender +
	// recipient + listLiveSessionMailboxes) shares one broad scan instead of
	// issuing one per call site (ga-q6ct Layer 3).
	idCache := &mailIdentitySessionCache{}
	roster := mailCityRosterFor(cfg, cityPath)
	if store != nil {
		if all {
			// A broadcast is addressed to every live mailbox, so it needs them all.
			validRecipients, err = listLiveSessionMailboxesCached(sessStore, idCache)
			if err != nil {
				fmt.Fprintf(stderr, "gc mail send: listing live sessions: %v\n", err) //nolint:errcheck // best-effort stderr
				return 1
			}
		} else {
			// One recipient is valid exactly when it resolves below, which
			// admits it; enumerating every live session first validated
			// nothing more.
			validRecipients = map[string]bool{"human": true}
		}
	}

	sender := from
	// runMetadata ties the message to the order run that sent it. It is read
	// here, while sender is still the bare default identity: a cross-city
	// send qualifies sender below.
	var runMetadata map[string]string
	if sender == "" {
		if store != nil {
			// The calling session resolves from its own bead id with one Get,
			// and the provider sends from it without resolving the address
			// again. Without that id, the default candidates resolve as before.
			identity, resolved, err := resolveHookIdentity(sessStore)
			if err != nil {
				fmt.Fprintf(stderr, "gc mail send: invalid sender %q: %v\n", os.Getenv("GC_SESSION_ID"), err) //nolint:errcheck // best-effort stderr
				return 1
			}
			if resolved && identity.mailboxAddress() != "" {
				sender = identity.mailboxAddress()
				identity.pinSender(mp)
			} else {
				var ok bool
				sender, ok = resolveDefaultMailSenderForCommandCached(cityPath, cfg, sessStore, stderr, "gc mail send", idCache)
				if !ok {
					return 1
				}
			}
		} else {
			var ok bool
			if sender, ok = defaultMailSender(stderr, "gc mail send"); !ok {
				return 1
			}
		}
		runMetadata = orderMailRunMetadata(sender)
	} else if store != nil {
		var ok bool
		if sender, ok = resolveExplicitMailSender(roster, cityPath, cfg, sessStore, sender, idCache, stderr, "gc mail send"); !ok {
			return 1
		}
	}

	var nf nudgeFunc
	if notify && store != nil {
		nf = newMailNudgeFunc(sender, ref)
	} else if notify {
		// Storeless (exec:) send with notification requested: without the
		// store there is no recipient wake AND no way to run the cloud-seat
		// --ref guard. Never skip that silently — a cloud-wake recipient
		// would simply never hear about the mail.
		fmt.Fprintln(stderr, "gc mail send: warning: no city store available — the recipient will NOT be notified (and a cloud-wake recipient cannot be detected); the mail bead is still written") //nolint:errcheck // best-effort stderr
	}

	// When --to is set, prepend it to args so doMailSend sees [to, body].
	if to != "" && !all {
		args = append([]string{to}, args...)
	}

	// When -s/-m flags provide subject/body, use them.
	if subject != "" || message != "" {
		if all {
			allBody := message
			if allBody == "" && len(args) > 0 {
				allBody = args[0]
			}
			args = []string{subject, allBody}
		} else {
			body := message
			if body == "" && len(args) > 1 {
				body = strings.Join(args[1:], " ")
			}
			args = []string{args[0], subject, body}
		}
	}
	// foreign marks a send addressed to a peer city. Phase 1 moves no store,
	// so such a send is written HERE; the warning after the write says so.
	foreign := false
	if !all && len(args) > 0 && store != nil {
		canonicalTo, err := resolveMailRecipientIdentityCached(cityPath, cfg, sessStore, args[0], idCache)
		if err != nil {
			fmt.Fprintf(stderr, "gc mail send: unknown recipient %q: %v\n", args[0], err) //nolint:errcheck // best-effort stderr
			if errors.Is(err, session.ErrSessionNotFound) {
				if hint := crossTownRecipientHint(cfg, args[0], DefaultPath()); hint != "" {
					fmt.Fprintln(stderr, hint) //nolint:errcheck // best-effort stderr
				}
			}
			return 1
		}
		args[0] = canonicalTo
		if validRecipients != nil {
			validRecipients[canonicalTo] = true
		}
		// Cross-city classification runs BEFORE local wake resolution: a
		// foreign recipient never reaches resolveNudgeTarget, so a local
		// alias that happens to share a peer's address shape cannot turn a
		// cross-city send into a cloud-wake refusal.
		if kind, _ := roster.ResolveCityAddress(canonicalTo); kind == mail.CityAddressForeign {
			foreign = true
			// The target town's rendered roster decides whether the seat
			// exists there; an absent seat or an unreadable list refuses
			// before any write. canonicalTo is the stored form.
			if refused, code := crossCitySendGate(roster, canonicalTo, jsonOut, stdout, stderr); refused {
				return code
			}
			if notify {
				msg := crossCityNotifyRefusal("gc mail send", canonicalTo)
				if jsonOut {
					return writeJSONError(stdout, stderr, "cross_city_notify", msg, 1)
				}
				fmt.Fprintln(stderr, msg) //nolint:errcheck // best-effort stderr
				return 1
			}
			// Qualify the stored sender so the recipient's plain reply
			// resolves back to this city.
			sender = roster.QualifySender(sender)
		}
		// Cloud-wake guard rail (design §5.3): a notified recipient whose
		// seat selects claude-cloud needs a reachable ref, and the refusal
		// happens BEFORE any bead is written so the sender just re-runs
		// with --ref. Resolution failures fall through — the nudge path
		// surfaces them after the send exactly as before.
		if cloudWakeGuardApplies(foreign, nf != nil, canonicalTo, ref) {
			if target, terr := resolveMailWakeTarget(canonicalTo, discardNudgeTargetResolver); terr == nil &&
				strings.TrimSpace(target.agent.WakeTransport) == config.WakeTransportClaudeCloud {
				fmt.Fprintf(stderr, "gc mail send: recipient %q is a cloud-wake seat (wake_transport=%s); pass --ref <https URL into its GitHub working surface> so its wake hint points at content it can reach (its sandbox cannot read bead:// refs), or --no-notify to send mail without a wake\n", canonicalTo, config.WakeTransportClaudeCloud) //nolint:errcheck // best-effort stderr
				return 1
			}
		}
	} else if !all && len(args) > 0 && roster.Enabled() {
		// Storeless send (exec: provider, no city store): the roster still
		// classifies the recipient. Without a store nothing can be
		// session-resolved, so an unknown city is refused here (never
		// written to a literal mailbox), --notify keeps its cross-city
		// refusal, and a foreign send still stores a qualified sender.
		// A local-city prefix is stripped FIRST (<local>/<addr> is <addr>,
		// single-level, as the store-backed resolver does) and the
		// remainder — the exact string the provider receives — is what
		// gets classified and gated.
		kind, addr := roster.ResolveCityAddress(args[0])
		if kind == mail.CityAddressLocal {
			args[0] = addr
			kind, addr = roster.ResolveCityAddress(args[0])
			if kind == mail.CityAddressLocal {
				kind = mail.CityAddressNone
			}
		}
		switch kind {
		case mail.CityAddressForeign:
			args[0] = addr
			foreign = true
			if refused, code := crossCitySendGate(roster, addr, jsonOut, stdout, stderr); refused {
				return code
			}
			if notify {
				msg := crossCityNotifyRefusal("gc mail send", addr)
				if jsonOut {
					return writeJSONError(stdout, stderr, "cross_city_notify", msg, 1)
				}
				fmt.Fprintln(stderr, msg) //nolint:errcheck // best-effort stderr
				return 1
			}
			sender = roster.QualifySender(sender)
		default:
			if refuse := mail.RefuseUnknownCity(mail.ErrUnresolvedCityProbe, args[0], roster, cfg.LocalAddressPrefixes()); refuse != nil && !errors.Is(refuse, mail.ErrUnresolvedCityProbe) {
				msg := fmt.Sprintf("gc mail send: unknown recipient %q: %v", args[0], refuse)
				if jsonOut {
					return writeJSONError(stdout, stderr, "cross_city_unknown_city", msg, 1)
				}
				fmt.Fprintln(stderr, msg) //nolint:errcheck // best-effort stderr
				return 1
			}
		}
	}

	if all {
		rec := openCityRecorder(stderr)
		var cov *broadcastCoverage
		if cfg != nil && sessStore != nil {
			if open, oerr := listMailIdentitySessions(sessStore, idCache); oerr == nil {
				cov = &broadcastCoverage{open: open}
				for i := range cfg.NamedSessions {
					if q := strings.TrimSpace(cfg.NamedSessions[i].QualifiedName()); q != "" {
						cov.configured = append(cov.configured, q)
					}
				}
			}
		}
		return doMailSendAllCoverageRun(mp, rec, crossCityBroadcastRecipients(roster, validRecipients, stderr), sender, args, nf, jsonOut, cov, runMetadata, stdout, stderr)
	}

	rec := openCityRecorder(stderr)
	sendCode := doMailSendJSONRun(mp, rec, validRecipients, sender, args, nf, dedupKey, runMetadata, jsonOut, stdout, stderr)
	if sendCode == 0 && foreign && len(args) > 0 {
		fmt.Fprintln(stderr, localForeignSendWarning(args[0])) //nolint:errcheck // best-effort stderr
	}
	return sendCode
}

// doMailSend creates a message addressed to a recipient. args is [to, subject, body]
// or [to, body] (subject="" if no -s flag). When nudgeFn is non-nil, the
// recipient is nudged after message creation (skipped for "human").
func doMailSend(mp mail.Provider, rec events.Recorder, validRecipients map[string]bool, sender string, args []string, nudgeFn nudgeFunc, stdout, stderr io.Writer) int {
	return doMailSendJSON(mp, rec, validRecipients, sender, args, nudgeFn, "", false, stdout, stderr)
}

// doMailSendJSON is doMailSend with the JSON-output and dedup controls exposed.
// A non-empty dedupKey routes through the provider's [mail.DedupSender]
// capability; providers without it fall back to a plain send (fail-open, since
// a duplicate notification beats a silently dropped one).
func doMailSendJSON(mp mail.Provider, rec events.Recorder, validRecipients map[string]bool, sender string, args []string, nudgeFn nudgeFunc, dedupKey string, jsonOut bool, stdout, stderr io.Writer) int {
	return doMailSendJSONRun(mp, rec, validRecipients, sender, args, nudgeFn, dedupKey, nil, jsonOut, stdout, stderr)
}

// doMailSendJSONRun is doMailSendJSON with runMetadata, which a provider
// implementing [mail.MetadataSender] stamps on the new message.
func doMailSendJSONRun(mp mail.Provider, rec events.Recorder, validRecipients map[string]bool, sender string, args []string, nudgeFn nudgeFunc, dedupKey string, runMetadata map[string]string, jsonOut bool, stdout, stderr io.Writer) int {
	if len(args) < 2 {
		fmt.Fprintln(stderr, "gc mail send: usage: gc mail send <to> <body>  OR  gc mail send <to> -s <subject> [-m <body>]") //nolint:errcheck // best-effort stderr
		return 1
	}
	to := args[0]

	var subject, body string
	if len(args) >= 3 {
		// [to, subject, body] — from -s/-m flags.
		subject = args[1]
		body = args[2]
	} else {
		// [to, body] — positional arg, no subject.
		body = strings.Join(args[1:], " ")
	}

	if validRecipients != nil && !validRecipients[to] {
		fmt.Fprintf(stderr, "gc mail send: unknown recipient %q\n", to) //nolint:errcheck // best-effort stderr
		return 1
	}

	var (
		m          mail.Message
		suppressed bool
		err        error
	)
	ms, canStampRun := mp.(mail.MetadataSender)
	if runMetadata != nil && !canStampRun {
		fmt.Fprintln(stderr, "gc mail send: mail provider cannot record the sending order run on the message") //nolint:errcheck // best-effort stderr
	}
	switch {
	case dedupKey != "" && runMetadata != nil && canStampRun:
		m, suppressed, err = ms.SendDedupedWithMetadata(sender, to, subject, body, dedupKey, runMetadata)
	case dedupKey != "":
		if ds, ok := mp.(mail.DedupSender); ok {
			m, suppressed, err = ds.SendDeduped(sender, to, subject, body, dedupKey)
		} else {
			fmt.Fprintln(stderr, "gc mail send: mail provider does not support --dedup; sending without dedup") //nolint:errcheck // best-effort stderr
			m, err = mp.Send(sender, to, subject, body)
		}
	case runMetadata != nil && canStampRun:
		m, err = ms.SendWithMetadata(sender, to, subject, body, runMetadata)
	default:
		m, err = mp.Send(sender, to, subject, body)
	}
	telemetry.RecordMailOp(context.Background(), "send", err)
	if err != nil {
		if code := classifyMailWriteFailure(stderr, "gc mail send", err); code != 0 {
			if jsonOut {
				return writeMailVerdictJSON(stdout, stderr, "gc mail send", "mail.send", "send", code, err)
			}
			return code
		}
		fmt.Fprintf(stderr, "gc mail send: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	if suppressed {
		// Nothing was created: no mail.sent event, no nudge — the point of
		// dedup is that the recipient was already notified by m.
		if jsonOut {
			summary := summarizeMailMessage(m)
			return writeCLIJSONLineOrExit(stdout, stderr, "gc mail send", mailActionResult{SchemaVersion: "1", OK: true, Command: "mail.send", Action: "send", ID: m.ID, Message: &summary, AlreadyDone: true, Count: intRef(0)})
		}
		fmt.Fprintf(stdout, "Suppressed duplicate of %s to %s (dedup key %q)\n", m.ID, to, dedupKey) //nolint:errcheck // best-effort stdout
		return 0
	}
	rec.Record(events.Event{
		Type:    events.MailSent,
		Actor:   m.From,
		Subject: m.ID,
		Message: to,
		Payload: mailEventPayload(&m),
	})
	// escalate.sh's send timeout reads this line as proof the mail was written, so it precedes the nudge.
	if !jsonOut {
		fmt.Fprintf(stdout, "Sent message %s to %s\n", m.ID, to) //nolint:errcheck // best-effort stdout
	}

	// Nudge recipient if requested and recipient is not human.
	notified := false
	var notifyOps []string
	var held *mailNotifyHeldError
	if nudgeFn != nil && to != "human" {
		opID, err := nudgeFn(to, m.ID)
		switch {
		case errors.As(err, &held):
			reportMailNotifyHeld(stderr, "gc mail send", to, held)
			notifyOps = appendNotifyOp(notifyOps, opID) // queued and recorded
		case err != nil:
			fmt.Fprintf(stderr, "gc mail send: nudge failed: %v\n", err) //nolint:errcheck // best-effort stderr
		default:
			notified = true
			notifyOps = appendNotifyOp(notifyOps, opID)
		}
	}
	if jsonOut {
		summary := summarizeMailMessage(m)
		res := mailActionResult{SchemaVersion: "1", OK: true, Command: "mail.send", Action: "send", ID: m.ID, Message: &summary, Messages: []mailMessageSummary{summary}, Count: intRef(1), Notified: notified, NotifyOpIDs: notifyOps}
		if held != nil {
			res.Held, res.HeldReason = true, held.Reason
		}
		return writeCLIJSONLineOrExit(stdout, stderr, "gc mail send", res)
	}
	return 0
}

// reportMailNotifyHeld tells the sender a notify was held by the
// human-prompt guard rather than delivered (ga-8xlls0). The mail is written
// and the notice queued; only the wake is late.
func reportMailNotifyHeld(stderr io.Writer, cmdName, to string, held *mailNotifyHeldError) {
	saw := to + "'s input box has unsent text or a dialog"
	switch held.Reason {
	case "", tmux.NudgeDeferReasonComposerNotFound, tmux.NudgeDeferReasonCaptureFailed:
		// The guard refused because it could not tell, not because it saw one.
		saw = "could not confirm that " + to + "'s input box was free"
	case tmux.NudgeDeferReasonShellMode:
		saw = to + "'s input box is in shell mode"
	}
	reason := held.Reason
	if reason == "" {
		reason = "reason unknown"
	}
	typed := ""
	switch {
	case held.AfterTyping:
		typed = "; some of the wake text reached the box and was not submitted"
	case held.MaybeTyped:
		typed = "; the wake text may have reached the box, and was not submitted"
	}
	fmt.Fprintf(stderr, "%s: held: %s (%s); the notice is queued for its next safe boundary, not delivered now%s\n", cmdName, saw, reason, typed) //nolint:errcheck // best-effort stderr
}

// doMailSendAll broadcasts a message to all live session mailboxes (excluding the
// sender and "human"). With --all, args is [subject, body] or [body].
func doMailSendAll(mp mail.Provider, rec events.Recorder, validRecipients map[string]bool, sender string, args []string, stdout, stderr io.Writer) int {
	return doMailSendAllJSON(mp, rec, validRecipients, sender, args, nil, false, stdout, stderr)
}

func doMailSendAllJSON(mp mail.Provider, rec events.Recorder, validRecipients map[string]bool, sender string, args []string, nudgeFn nudgeFunc, jsonOut bool, stdout, stderr io.Writer) int {
	return doMailSendAllCoverage(mp, rec, validRecipients, sender, args, nudgeFn, jsonOut, nil, stdout, stderr)
}

// broadcastCoverage carries what --all needs to name the configured seats it
// did not reach: the configured named-session identities and the open session
// Infos the recipient set was built from.
type broadcastCoverage struct {
	configured []string
	open       []session.Info
}

// unreachedConfiguredSeats returns the configured named-session identities that
// no sent broadcast copy reached, sorted. A seat is reached when an open session
// bound to it (by configured-named identity, or whose mailbox address IS the
// identity) received a copy. The join goes through the session's
// configured_named_identity metadata, never by string-comparing the identity to
// the mailbox alias: the two can differ ("qcore/cherub-law.pam" vs "qcore/pam"),
// and a string compare would report a seat that got the mail as skipped. The
// sender's own seat is excluded, not unreached.
func unreachedConfiguredSeats(cov *broadcastCoverage, sent map[string]bool, sender string) []string {
	if cov == nil {
		return nil
	}
	reached := map[string]bool{}
	for _, info := range cov.open {
		if info.Closed {
			continue
		}
		addr := session.MailboxAddressFromInfo(info)
		if !sent[addr] && addr != sender {
			continue
		}
		if id := strings.TrimSpace(info.ConfiguredNamedIdentity); id != "" {
			reached[id] = true
		}
		reached[addr] = true
	}
	var out []string
	seen := map[string]bool{}
	for _, q := range cov.configured {
		if q == "" || seen[q] || q == sender || reached[q] {
			continue
		}
		seen[q] = true
		out = append(out, q)
	}
	sort.Strings(out)
	return out
}

func doMailSendAllCoverage(mp mail.Provider, rec events.Recorder, validRecipients map[string]bool, sender string, args []string, nudgeFn nudgeFunc, jsonOut bool, cov *broadcastCoverage, stdout, stderr io.Writer) int {
	return doMailSendAllCoverageRun(mp, rec, validRecipients, sender, args, nudgeFn, jsonOut, cov, nil, stdout, stderr)
}

// doMailSendAllCoverageRun is doMailSendAllCoverage that also stamps each
// message with runMetadata (the sending order run, ga-uf77nc) when non-nil.
func doMailSendAllCoverageRun(mp mail.Provider, rec events.Recorder, validRecipients map[string]bool, sender string, args []string, nudgeFn nudgeFunc, jsonOut bool, cov *broadcastCoverage, runMetadata map[string]string, stdout, stderr io.Writer) int {
	if len(args) < 1 {
		fmt.Fprintln(stderr, "gc mail send --all: usage: gc mail send --all <body>") //nolint:errcheck // best-effort stderr
		return 1
	}

	var subject, body string
	if len(args) >= 2 {
		subject = args[0]
		body = args[1]
	} else {
		body = args[0]
	}

	// Collect recipients in sorted order for deterministic output.
	var recipients []string
	for r := range validRecipients {
		if r == sender || r == "human" {
			continue
		}
		recipients = append(recipients, r)
	}
	sort.Strings(recipients)

	if len(recipients) == 0 {
		fmt.Fprintln(stderr, "gc mail send --all: no recipients (all live sessions excluded)") //nolint:errcheck // best-effort stderr
		return 1
	}

	var sent []mailMessageSummary
	var notifyOps []string
	sentTo := map[string]bool{}
	notified := false
	var heldRecipients []string
	// A failure for one recipient does not stop the broadcast. Stopping at
	// recipient k told the operator to re-send, and the re-run duplicated to
	// recipients 1..k-1 (ga-0ejdbv review finding 3). Every recipient is
	// attempted and the summary names exactly who needs what.
	var lost, failed, unconfirmed, attemptedFailed []string
	var unconfirmedRecipients []mailUnconfirmedRecipient
	ms, canStampRun := mp.(mail.MetadataSender)
	if runMetadata != nil && !canStampRun {
		fmt.Fprintln(stderr, "gc mail send --all: mail provider cannot record the sending order run on the message") //nolint:errcheck // best-effort stderr
	}
	for _, to := range recipients {
		var m mail.Message
		var err error
		if runMetadata != nil && canStampRun {
			m, err = ms.SendWithMetadata(sender, to, subject, body, runMetadata)
		} else {
			m, err = mp.Send(sender, to, subject, body)
		}
		if err != nil {
			attemptedFailed = append(attemptedFailed, to)
			switch id, isUnconfirmed := mail.UnconfirmedMessageID(err); {
			case isUnconfirmed:
				fmt.Fprintf(stderr, "gc mail send --all: sending to %s: DELIVERY UNCONFIRMED as %s: %v\n", to, id, err) //nolint:errcheck // best-effort stderr
				unconfirmed = append(unconfirmed, fmt.Sprintf("%s (%s)", to, id))
				unconfirmedRecipients = append(unconfirmedRecipients, mailUnconfirmedRecipient{To: to, ID: id})
			case errors.Is(err, beadmail.ErrNotPersisted):
				fmt.Fprintf(stderr, "gc mail send --all: sending to %s: NOT DELIVERED: %v\n", to, err) //nolint:errcheck // best-effort stderr
				lost = append(lost, to)
			default:
				fmt.Fprintf(stderr, "gc mail send --all: sending to %s: %v\n", to, err) //nolint:errcheck // best-effort stderr
				failed = append(failed, to)
			}
			continue
		}
		rec.Record(events.Event{
			Type:    events.MailSent,
			Actor:   m.From,
			Subject: m.ID,
			Message: to,
			Payload: mailEventPayload(&m),
		})
		sent = append(sent, summarizeMailMessage(m))
		sentTo[to] = true
		if !jsonOut {
			fmt.Fprintf(stdout, "Sent message %s to %s\n", m.ID, to) //nolint:errcheck // best-effort stdout
		}

		if nudgeFn != nil {
			var held *mailNotifyHeldError
			opID, err := nudgeFn(to, m.ID)
			switch {
			case errors.As(err, &held):
				heldRecipients = append(heldRecipients, to)
				reportMailNotifyHeld(stderr, "gc mail send", to, held)
				notifyOps = appendNotifyOp(notifyOps, opID) // queued and recorded
			case err != nil:
				fmt.Fprintf(stderr, "gc mail send --all: nudge %s failed: %v\n", to, err) //nolint:errcheck // best-effort stderr
			default:
				notified = true
				notifyOps = appendNotifyOp(notifyOps, opID)
			}
		}
	}
	// Under-delivery is loud, never silent (ga-dwgz52): a policy broadcast that
	// reaches a minority must say so, and name who got nothing.
	// A recipient whose send failed or is unconfirmed WAS attempted: it is
	// named in the failure summary below, never in the "got NOTHING, mail each
	// by address" warning, whose advice would be a blind re-send.
	attempted := make(map[string]bool, len(sentTo)+len(attemptedFailed))
	for to := range sentTo {
		attempted[to] = true
	}
	for _, to := range attemptedFailed {
		attempted[to] = true
	}
	unreached := unreachedConfiguredSeats(cov, attempted, sender)
	if len(unreached) > 0 {
		fmt.Fprintf(stderr, "gc mail send --all: WARNING: reached %d open mailbox(es); %d configured named seat(s) had no open session and got NOTHING: %s. --all covers open sessions only; mail each by address to reach it.\n", len(sent), len(unreached), strings.Join(unreached, ", ")) //nolint:errcheck // best-effort stderr
	}
	code := reportMailSendAllFailures(stderr, len(sent), lost, failed, unconfirmed)
	if jsonOut {
		// Written on failure too: a JSON caller must learn which recipients
		// already have the message, or it re-runs --all and duplicates to
		// them (ga-0ejdbv round 3). The exit code still carries the verdict.
		res := mailActionResult{SchemaVersion: "1", OK: code == 0, Command: "mail.send", Action: "send", Messages: sent, Count: intRef(len(sent)), Notified: notified, NotifyOpIDs: notifyOps, HeldRecipients: heldRecipients, Unreached: unreached, Lost: lost, Failed: failed, Unconfirmed: unconfirmedRecipients}
		if code != 0 {
			// The shared failure shape (ok=false + error), so a consumer that
			// reads error.exit_code keeps working (ga-0ejdbv round 4).
			res.Error = &jsonSchemaErrorDetail{Code: "mail_send_all_partial", Message: fmt.Sprintf("delivered to %d; lost %d, failed %d, unconfirmed %d; do not re-run --all", len(sent), len(lost), len(failed), len(unconfirmed)), ExitCode: code}
		}
		if w := writeCLIJSONLineOrExit(stdout, stderr, "gc mail send", res); w != 0 && code == 0 {
			return w
		}
	}
	return code
}

// reportMailSendAllFailures summarizes a broadcast's per-recipient failures
// so a follow-up touches only the recipients that need it: a verified-absent
// message is re-sent to exactly those recipients, an unconfirmed one is
// checked by ID first. The exit code is the most actionable verdict present:
// verified loss (5), then any other failure (1), then unconfirmed (6).
func reportMailSendAllFailures(stderr io.Writer, delivered int, lost, failed, unconfirmed []string) int {
	if len(lost)+len(failed)+len(unconfirmed) == 0 {
		return 0
	}
	fmt.Fprintf(stderr, "gc mail send --all: delivered to %d recipient(s); do NOT re-run --all, which would send them a second copy.\n", delivered) //nolint:errcheck // best-effort stderr
	if len(lost) > 0 {
		fmt.Fprintf(stderr, "  NOT DELIVERED, re-send to each by address: %s\n", strings.Join(lost, ", ")) //nolint:errcheck // best-effort stderr
	}
	if len(failed) > 0 {
		fmt.Fprintf(stderr, "  FAILED (see the errors above), re-send to each by address: %s\n", strings.Join(failed, ", ")) //nolint:errcheck // best-effort stderr
	}
	if len(unconfirmed) > 0 {
		fmt.Fprintf(stderr, "  UNCONFIRMED, may have landed; check each ID with \""+mailStorageCheckCommand("<id>")+"\" before re-sending: %s\n", strings.Join(unconfirmed, ", ")) //nolint:errcheck // best-effort stderr
		fmt.Fprintln(stderr, "  "+mailStorageCheckReading)                                                                                                                         //nolint:errcheck // best-effort stderr
	}
	switch {
	case len(lost) > 0:
		return mailSendNotPersistedExit
	case len(failed) > 0:
		return 1
	default:
		return mailSendUnconfirmedExit
	}
}

// cmdMailInbox is the CLI entry point for checking the inbox.
func cmdMailInbox(args []string, stdout, stderr io.Writer) int {
	return cmdMailInboxWithJSON(args, false, stdout, stderr)
}

func cmdMailInboxWithJSON(args []string, jsonOut bool, stdout, stderr io.Writer) int {
	// Remote city: read the far-side mailbox over the control plane (see
	// mail_remote.go). Same deferral of "no city discoverable" as mail send.
	if remoteC, isRemote, remoteTgt, rerr := resolveReadTargetEcho(); rerr != nil && !isCityDiscoveryNotFound(rerr) {
		fmt.Fprintf(stderr, "gc mail inbox: %v\n", rerr) //nolint:errcheck // best-effort stderr
		return 1
	} else if isRemote {
		return cmdMailInboxRemote(remoteC, remoteTgt, args, jsonOut, stdout, stderr)
	}
	mp, code := openCityMailProvider(stderr, "gc mail inbox")
	if mp == nil {
		return code
	}

	target, ok := resolveMailTargetFromArgs(args, stderr, "gc mail inbox")
	if !ok {
		return 1
	}

	return doMailInboxTargetWithJSON(mp, target, jsonOut, stdout, stderr)
}

type mailInboxReader interface {
	Inbox(recipient string) ([]mail.Message, error)
}

// doMailInbox lists unread messages for a recipient.
func doMailInbox(mp mailInboxReader, recipient string, stdout, stderr io.Writer) int {
	return doMailInboxTarget(mp, resolvedMailTarget{display: recipient, recipients: []string{recipient}}, stdout, stderr)
}

func doMailInboxTarget(mp mailInboxReader, target resolvedMailTarget, stdout, stderr io.Writer) int {
	return doMailInboxTargetWithJSON(mp, target, false, stdout, stderr)
}

func doMailInboxTargetWithJSON(mp mailInboxReader, target resolvedMailTarget, jsonOut bool, stdout, stderr io.Writer) int {
	var messages []mail.Message
	inbox, ok, err := sessionInboxForTarget(mp, target)
	switch {
	case ok && err == nil:
		messages = inbox.Unread()
	case !ok:
		messages, err = collectUnreadMailMessages(mp, mp.Inbox, target.recipients)
	}
	if err != nil {
		fmt.Fprintf(stderr, "gc mail inbox: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}

	if jsonOut {
		if err := writeCLIJSONLine(stdout, mailInboxJSONResult{
			SchemaVersion: "1",
			Recipient:     target.display,
			Recipients:    jsonRecipients(target),
			Messages:      messages,
		}); err != nil {
			fmt.Fprintf(stderr, "gc mail inbox: %v\n", err) //nolint:errcheck
			return 1
		}
		return 0
	}

	if len(messages) == 0 {
		fmt.Fprintf(stdout, "No unread messages for %s\n", target.display) //nolint:errcheck // best-effort stdout
		return 0
	}

	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tFROM\tSUBJECT\tBODY") //nolint:errcheck // best-effort stdout
	for _, m := range messages {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", m.ID, m.From, m.Subject, truncate(m.Body, 60)) //nolint:errcheck // best-effort stdout
	}
	tw.Flush() //nolint:errcheck // best-effort stdout
	return 0
}

func cmdMailReadWithJSON(args []string, jsonOut bool, stdout, stderr io.Writer) int {
	mp, code := openCityMailProvider(stderr, "gc mail read")
	if mp == nil {
		return code
	}
	rec := openCityRecorder(stderr)
	return doMailReadWithJSON(mp, rec, args, jsonOut, stdout, stderr)
}

// doMailRead displays a message and marks it as read. Accepts an injected
// provider and recorder for testability.
func doMailRead(mp mail.Provider, rec events.Recorder, args []string, stdout, stderr io.Writer) int {
	return doMailReadWithJSON(mp, rec, args, false, stdout, stderr)
}

func doMailReadWithJSON(mp mail.Provider, rec events.Recorder, args []string, jsonOut bool, stdout, stderr io.Writer) int {
	if len(args) < 1 {
		fmt.Fprintln(stderr, "gc mail read: missing message ID") //nolint:errcheck // best-effort stderr
		return 1
	}
	id := args[0]

	m, err := mp.Read(id)
	telemetry.RecordMailOp(context.Background(), "read", err)
	if err != nil {
		fmt.Fprintf(stderr, "gc mail read: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}

	rec.Record(events.Event{
		Type:    events.MailRead,
		Actor:   eventActor(),
		Subject: id,
		Payload: mailEventPayload(nil),
	})

	if jsonOut {
		if err := writeCLIJSONLine(stdout, mailMessageJSONResult{
			SchemaVersion: "1",
			Message:       m,
		}); err != nil {
			fmt.Fprintf(stderr, "gc mail read: %v\n", err) //nolint:errcheck
			return 1
		}
	} else {
		printMessage(m, stdout)
	}

	return 0
}

func cmdMailPeekWithJSON(args []string, jsonOut bool, stdout, stderr io.Writer) int {
	// The missing-ID guard stays PRE-resolve: in the hand-written form it ran
	// before resolveReadTarget, so on the no-args path resolution/provider side
	// effects never happen. Keeping it here preserves that exactly.
	if len(args) < 1 {
		fmt.Fprintln(stderr, "gc mail peek: missing message ID") //nolint:errcheck // best-effort stderr
		return 1
	}
	// onResolveErr preserves mail peek's distinctive behavior: a resolve error
	// (including a remote-client build error) falls back to the local read with
	// no error line and no route= log — exactly the old `if err != nil` branch.
	return routeReadCmdWithHooks("mail peek", stderr, readCmdHooks{
		onResolveErr: func(error) int { return doMailPeekFallback(args, jsonOut, stdout, stderr) },
	}, mailPeekAPIClient, func(cityPath string, c *api.Client, nilReason string) int {
		return routeMailPeek(cityPath, args, c, nilReason, jsonOut, stdout, stderr)
	})
}

// mailPeekAPIClient returns (client, "") when the API path is available,
// or (nil, reason) when the caller should fall back. Indirected through a
// var so tests inject a client pointed at httptest.Server.
var mailPeekAPIClient = func(cityPath string) (*api.Client, string) {
	if c := apiClient(cityPath); c != nil {
		return c, ""
	}
	return nil, apiClientFallbackReason(cityPath)
}

// routeMailPeek dispatches `mail peek` to the supervisor API when a
// controller is up; otherwise falls back to the local mail-provider path.
// Emits exactly one route=... log line per exit path (gated on GC_DEBUG).
func routeMailPeek(_ string, args []string, c *api.Client, nilReason string, jsonOut bool, stdout, stderr io.Writer) int {
	id := args[0]
	var cr api.CachedRead[mail.Message]
	return routeRead(c, "mail peek", nilReason, stderr,
		func() error {
			var err error
			cr, err = c.GetMail(id, "")
			return err
		},
		func() int {
			if jsonOut {
				if err := writeCLIJSONLine(stdout, mailMessageJSONResult{
					SchemaVersion: "1",
					Message:       cr.Body,
				}); err != nil {
					fmt.Fprintf(stderr, "gc mail peek: %v\n", err) //nolint:errcheck
					return 1
				}
				return 0
			}
			printMessage(cr.Body, stdout)
			writeCacheAgeFooter(stderr, cr.AgeSeconds, cr.Refresh)
			return 0
		},
		func() int { return doMailPeekFallback(args, jsonOut, stdout, stderr) },
	)
}

// doMailPeekFallback is the direct-bd path for `gc mail peek`.
func doMailPeekFallback(args []string, jsonOut bool, stdout, stderr io.Writer) int {
	mp, code := openCityMailProvider(stderr, "gc mail peek")
	if mp == nil {
		return code
	}
	return doMailPeekWithJSON(mp, args, jsonOut, stdout, stderr)
}

// doMailPeek displays a message without marking it as read.
func doMailPeek(mp mail.Provider, args []string, stdout, stderr io.Writer) int {
	return doMailPeekWithJSON(mp, args, false, stdout, stderr)
}

func doMailPeekWithJSON(mp mail.Provider, args []string, jsonOut bool, stdout, stderr io.Writer) int {
	if len(args) < 1 {
		fmt.Fprintln(stderr, "gc mail peek: missing message ID") //nolint:errcheck // best-effort stderr
		return 1
	}
	id := args[0]

	m, err := mp.Get(id)
	if err != nil {
		fmt.Fprintf(stderr, "gc mail peek: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}

	if jsonOut {
		if err := writeCLIJSONLine(stdout, mailMessageJSONResult{
			SchemaVersion: "1",
			Message:       m,
		}); err != nil {
			fmt.Fprintf(stderr, "gc mail peek: %v\n", err) //nolint:errcheck
			return 1
		}
		return 0
	}

	printMessage(m, stdout)
	return 0
}

// cmdMailReply replies to a message.
func cmdMailReply(args []string, subject, message string, notify bool, stdout, stderr io.Writer) int {
	return cmdMailReplyJSON(args, subject, message, notify, false, stdout, stderr)
}

func cmdMailReplyJSON(args []string, subject, message string, notify bool, jsonOut bool, stdout, stderr io.Writer) int {
	return cmdMailReplyFromJSON(args, "", subject, message, notify, jsonOut, stdout, stderr)
}

// cmdMailReplyFromJSON is cmdMailReplyJSON with an explicit sender: from ==
// "" takes the default sender, refused when the process has no identity.
func cmdMailReplyFromJSON(args []string, from, subject, message string, notify bool, jsonOut bool, stdout, stderr io.Writer) int {
	if len(args) < 1 {
		fmt.Fprintln(stderr, "gc mail reply: missing message ID") //nolint:errcheck // best-effort stderr
		return 1
	}
	// Remote city: forward the reply over the control plane (see mail_remote.go).
	if remoteC, isRemote, remoteTgt, rerr := resolveWriteTarget(); rerr != nil && !isCityDiscoveryNotFound(rerr) {
		fmt.Fprintf(stderr, "gc mail reply: %v\n", rerr) //nolint:errcheck // best-effort stderr
		return 1
	} else if isRemote {
		if strings.TrimSpace(from) != "" {
			fmt.Fprintln(stderr, "gc mail reply: --from is not supported for a remote-city reply") //nolint:errcheck // best-effort stderr
			return 1
		}
		return cmdMailReplyRemote(remoteC, remoteTgt, args, subject, message, notify, jsonOut, stdout, stderr)
	}

	// The sender is settled before the provider or the event log is opened,
	// so a reply refused for want of an identity touches nothing on disk.
	sender, explicitFrom := strings.TrimSpace(from), strings.TrimSpace(from) != ""
	if !explicitFrom {
		var ok bool
		if sender, ok = defaultMailSender(stderr, "gc mail reply"); !ok {
			return 1
		}
	}

	mp, code := openCityMailProvider(stderr, "gc mail reply")
	if mp == nil {
		return code
	}
	rec := openCityRecorder(stderr)
	providerName := mailProviderName()
	var store beads.Store
	var cityPath string
	var cfg *config.City
	var notifySetupErr error
	// An explicit "human" needs the store too: only the session's own
	// identity says whether this caller may mail as the operator.
	if explicitFrom || sender != "human" || notify {
		switch {
		case strings.HasPrefix(providerName, "exec:"):
			var err error
			cityPath, err = resolveCity()
			if err == nil {
				cfg, _ = loadCityConfig(cityPath, stderr)
				store, err = openStoreAtForCity(cityPath, cityPath)
			}
			if err != nil {
				notifySetupErr = err
				store = nil
			}
		case !isStorelessMailProvider():
			var storeCode int
			store, storeCode = openCityStore(stderr, "gc mail reply")
			if store == nil {
				return storeCode
			}
			var err error
			cityPath, err = resolveCity()
			if err != nil {
				fmt.Fprintf(stderr, "gc mail reply: %v\n", err) //nolint:errcheck // best-effort stderr
				return 1
			}
			cfg, _ = loadCityConfig(cityPath, stderr)
		}
		if store != nil && (explicitFrom || sender != "human") {
			if explicitFrom {
				resolved, ok := resolveExplicitMailSender(mailCityRosterFor(cfg, cityPath), cityPath, cfg, cliSessionStore(store, cfg, cityPath), sender, nil, stderr, "gc mail reply")
				if !ok {
					return 1
				}
				sender = resolved
			} else {
				resolved, ok := resolveDefaultMailSenderForCommand(cityPath, cfg, cliSessionStore(store, cfg, cityPath), stderr, "gc mail reply")
				if !ok {
					return 1
				}
				sender = resolved
			}
		}
	}

	// Determine body from remaining args if -m not set.
	body := message
	if body == "" && len(args) > 1 {
		body = strings.Join(args[1:], " ")
	}

	// A reply into a foreign-origin thread crosses cities: refuse --notify
	// before any write, and store this city's sender city-qualified so
	// the far side's plain reply resolves back here.
	if cfg == nil {
		cityPath, cfg = ambientMailTargetConfig()
	}
	if roster := mailCityRosterFor(cfg, cityPath); roster.Enabled() {
		orig, getErr := mp.Get(args[0])
		if getErr != nil {
			// Fail closed: without the thread origin the cross-city rules
			// (notify refusal, sender qualification) cannot be applied.
			msg := fmt.Sprintf("gc mail reply: cannot verify thread origin for cross-city rules: %v", getErr)
			if jsonOut {
				return writeJSONError(stdout, stderr, "cross_city_origin_unverified", msg, 1)
			}
			fmt.Fprintln(stderr, msg) //nolint:errcheck // best-effort stderr
			return 1
		}
		// A thread whose origin names a city this roster does not know is
		// refused, never written to a literal mailbox nobody polls.
		if refuse := mail.RefuseUnknownCity(mail.ErrUnresolvedCityProbe, orig.From, roster, cfg.LocalAddressPrefixes()); refuse != nil && !errors.Is(refuse, mail.ErrUnresolvedCityProbe) {
			msg := "gc mail reply: reply origin " + refuse.Error()
			if jsonOut {
				return writeJSONError(stdout, stderr, "cross_city_unknown_origin", msg, 1)
			}
			fmt.Fprintln(stderr, msg) //nolint:errcheck // best-effort stderr
			return 1
		}
		if kind, _ := roster.ResolveCityAddress(orig.From); kind == mail.CityAddressForeign {
			// The one exception to the roster refusal: the thread's peer id
			// already resolved once, so the reply is written; a roster that
			// now disagrees is named, not obeyed.
			if seatErr := roster.CheckForeignSeat(orig.From); seatErr != nil {
				fmt.Fprintln(stderr, crossCityReplyRosterWarning(seatErr)) //nolint:errcheck // best-effort stderr
			}
			if notify {
				msg := crossCityNotifyRefusal("gc mail reply", orig.From)
				if jsonOut {
					return writeJSONError(stdout, stderr, "cross_city_notify", msg, 1)
				}
				fmt.Fprintln(stderr, msg) //nolint:errcheck // best-effort stderr
				return 1
			}
			sender = roster.QualifySender(sender)
		}
	}

	var nf nudgeFunc
	if notify && store != nil {
		nf = newMailNudgeFunc(sender, "")
	} else if notify && strings.HasPrefix(providerName, "exec:") && notifySetupErr != nil {
		fmt.Fprintf(stderr, "gc mail reply: --notify requested but no city store available; nudge skipped: %v\n", notifySetupErr) //nolint:errcheck // best-effort stderr
	}

	return doMailReplyJSON(mp, rec, args[0], sender, subject, body, nf, jsonOut, stdout, stderr)
}

// doMailReplyJSON creates a reply to an existing message.
func doMailReplyJSON(mp mail.Provider, rec events.Recorder, id, sender, subject, body string, nudgeFn nudgeFunc, jsonOut bool, stdout, stderr io.Writer) int {
	reply, err := mp.Reply(id, sender, subject, body)
	telemetry.RecordMailOp(context.Background(), "reply", err)
	if err != nil {
		if code := classifyMailWriteFailure(stderr, "gc mail reply", err); code != 0 {
			if jsonOut {
				return writeMailVerdictJSON(stdout, stderr, "gc mail reply", "mail.reply", "reply", code, err)
			}
			return code
		}
		fmt.Fprintf(stderr, "gc mail reply: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	rec.Record(events.Event{
		Type:    events.MailReplied,
		Actor:   reply.From,
		Subject: reply.ID,
		Message: reply.To,
		Payload: mailEventPayload(&reply),
	})
	if !jsonOut {
		fmt.Fprintf(stdout, "Replied to %s — sent message %s to %s\n", id, reply.ID, reply.To) //nolint:errcheck // best-effort stdout
	}

	notified := false
	var notifyOps []string
	var held *mailNotifyHeldError
	if nudgeFn != nil && reply.To != "human" {
		opID, err := nudgeFn(reply.To, reply.ID)
		switch {
		case errors.As(err, &held):
			reportMailNotifyHeld(stderr, "gc mail reply", reply.To, held)
			notifyOps = appendNotifyOp(notifyOps, opID) // queued and recorded
		case err != nil:
			fmt.Fprintf(stderr, "gc mail reply: nudge failed: %v\n", err) //nolint:errcheck // best-effort stderr
		default:
			notified = true
			notifyOps = appendNotifyOp(notifyOps, opID)
		}
	}
	if jsonOut {
		summary := summarizeMailMessage(reply)
		res := mailActionResult{SchemaVersion: "1", OK: true, Command: "mail.reply", Action: "reply", ID: reply.ID, Message: &summary, Messages: []mailMessageSummary{summary}, Count: intRef(1), Notified: notified, NotifyOpIDs: notifyOps}
		if held != nil {
			res.Held, res.HeldReason = true, held.Reason
		}
		return writeCLIJSONLineOrExit(stdout, stderr, "gc mail reply", res)
	}
	return 0
}

// cmdMailMarkRead marks a message as read.
func cmdMailMarkRead(args []string, stdout, stderr io.Writer) int {
	return cmdMailMarkReadJSON(args, false, stdout, stderr)
}

func cmdMailMarkReadJSON(args []string, jsonOut bool, stdout, stderr io.Writer) int {
	// Remote city: mark the far-side message read over the control plane (see
	// mail_remote.go). Same resolution contract as send/reply: a "no city
	// discoverable" error defers to the local path; any other resolution error
	// fails now, non-fallbackably.
	if remoteC, isRemote, remoteTgt, rerr := resolveWriteTarget(); rerr != nil && !isCityDiscoveryNotFound(rerr) {
		fmt.Fprintf(stderr, "gc mail mark-read: %v\n", rerr) //nolint:errcheck // best-effort stderr
		return 1
	} else if isRemote {
		return cmdMailMarkReadRemote(remoteC, remoteTgt, args, jsonOut, stdout, stderr)
	}
	mp, code := openCityMailProvider(stderr, "gc mail mark-read")
	if mp == nil {
		return code
	}
	rec := openCityRecorder(stderr)
	return doMailMarkReadJSON(mp, rec, args, jsonOut, stdout, stderr)
}

// doMailMarkRead marks a message as read.
func doMailMarkRead(mp mail.Provider, rec events.Recorder, args []string, stdout, stderr io.Writer) int {
	return doMailMarkReadJSON(mp, rec, args, false, stdout, stderr)
}

func doMailMarkReadJSON(mp mail.Provider, rec events.Recorder, args []string, jsonOut bool, stdout, stderr io.Writer) int {
	// Split like archive does: a shell can hand over "$IDS" as one argument,
	// which used to be looked up as a single id and fail "not found".
	ids := splitMessageIDArgs(args)
	if len(ids) < 1 {
		fmt.Fprintln(stderr, "gc mail mark-read: missing message ID") //nolint:errcheck // best-effort stderr
		return 1
	}
	exit := 0
	marked := make([]string, 0, len(ids))
	for _, id := range ids {
		if err := mp.MarkRead(id); err != nil {
			telemetry.RecordMailOp(context.Background(), "mark_read", err)
			if len(ids) > 1 {
				fmt.Fprintf(stderr, "gc mail mark-read %s: %v\n", id, err) //nolint:errcheck // best-effort stderr
			} else {
				fmt.Fprintf(stderr, "gc mail mark-read: %v\n", err) //nolint:errcheck // best-effort stderr
			}
			exit = 1
			continue
		}
		telemetry.RecordMailOp(context.Background(), "mark_read", nil)
		rec.Record(events.Event{
			Type:    events.MailMarkedRead,
			Actor:   eventActor(),
			Subject: id,
			Payload: mailEventPayload(nil),
		})
		marked = append(marked, id)
		if !jsonOut {
			fmt.Fprintf(stdout, "Marked %s as read\n", id) //nolint:errcheck // best-effort stdout
		}
	}
	if jsonOut && exit == 0 {
		result := mailActionResult{SchemaVersion: "1", OK: true, Command: "mail.mark-read", Action: "mark-read", IDs: marked, Count: intRef(len(marked))}
		if len(marked) == 1 {
			result.ID = marked[0]
		}
		return writeCLIJSONLineOrExit(stdout, stderr, "gc mail mark-read", result)
	}
	return exit
}

// cmdMailMarkUnread marks a message as unread.
func cmdMailMarkUnread(args []string, stdout, stderr io.Writer) int {
	return cmdMailMarkUnreadJSON(args, false, stdout, stderr)
}

func cmdMailMarkUnreadJSON(args []string, jsonOut bool, stdout, stderr io.Writer) int {
	mp, code := openCityMailProvider(stderr, "gc mail mark-unread")
	if mp == nil {
		return code
	}
	rec := openCityRecorder(stderr)
	return doMailMarkUnreadJSON(mp, rec, args, jsonOut, stdout, stderr)
}

// doMailMarkUnread marks a message as unread.
func doMailMarkUnread(mp mail.Provider, rec events.Recorder, args []string, stdout, stderr io.Writer) int {
	return doMailMarkUnreadJSON(mp, rec, args, false, stdout, stderr)
}

func doMailMarkUnreadJSON(mp mail.Provider, rec events.Recorder, args []string, jsonOut bool, stdout, stderr io.Writer) int {
	ids := splitMessageIDArgs(args)
	if len(ids) < 1 {
		fmt.Fprintln(stderr, "gc mail mark-unread: missing message ID") //nolint:errcheck // best-effort stderr
		return 1
	}
	exit := 0
	marked := make([]string, 0, len(ids))
	for _, id := range ids {
		if err := mp.MarkUnread(id); err != nil {
			telemetry.RecordMailOp(context.Background(), "mark_unread", err)
			if len(ids) > 1 {
				fmt.Fprintf(stderr, "gc mail mark-unread %s: %v\n", id, err) //nolint:errcheck // best-effort stderr
			} else {
				fmt.Fprintf(stderr, "gc mail mark-unread: %v\n", err) //nolint:errcheck // best-effort stderr
			}
			exit = 1
			continue
		}
		telemetry.RecordMailOp(context.Background(), "mark_unread", nil)
		rec.Record(events.Event{
			Type:    events.MailMarkedUnread,
			Actor:   eventActor(),
			Subject: id,
			Payload: mailEventPayload(nil),
		})
		marked = append(marked, id)
		if !jsonOut {
			fmt.Fprintf(stdout, "Marked %s as unread\n", id) //nolint:errcheck // best-effort stdout
		}
	}
	if jsonOut && exit == 0 {
		result := mailActionResult{SchemaVersion: "1", OK: true, Command: "mail.mark-unread", Action: "mark-unread", IDs: marked, Count: intRef(len(marked))}
		if len(marked) == 1 {
			result.ID = marked[0]
		}
		return writeCLIJSONLineOrExit(stdout, stderr, "gc mail mark-unread", result)
	}
	return exit
}

// cmdMailDelete deletes a message.
func cmdMailDelete(args []string, stdout, stderr io.Writer) int {
	return cmdMailDeleteJSON(args, false, stdout, stderr)
}

func cmdMailDeleteJSON(args []string, jsonOut bool, stdout, stderr io.Writer) int {
	mp, code := openCityMailProvider(stderr, "gc mail delete")
	if mp == nil {
		return code
	}
	rec := openCityRecorder(stderr)
	return doMailDeleteJSON(mp, rec, args, jsonOut, stdout, stderr)
}

// doMailDelete deletes one or more message beads (same as archive but
// different intent). Single-id behavior matches the pre-batch CLI
// byte-for-byte; multi-id uses mp.DeleteMany to preserve provider delete
// semantics.
func doMailDelete(mp mail.Provider, rec events.Recorder, args []string, stdout, stderr io.Writer) int {
	return doMailDeleteJSON(mp, rec, args, false, stdout, stderr)
}

func doMailDeleteJSON(mp mail.Provider, rec events.Recorder, args []string, jsonOut bool, stdout, stderr io.Writer) int {
	args = splitMessageIDArgs(args)
	if len(args) < 1 {
		fmt.Fprintln(stderr, "gc mail delete: missing message ID") //nolint:errcheck // best-effort stderr
		return 1
	}
	if len(args) == 1 {
		if jsonOut {
			return doMailDeleteSingleJSON(mp, rec, args[0], true, stdout, stderr)
		}
		return doMailDeleteSingle(mp, rec, args[0], stdout, stderr)
	}
	if jsonOut {
		return doMailDeleteManyJSON(mp, rec, args, true, stdout, stderr)
	}
	return doMailDeleteMany(mp, rec, args, stdout, stderr)
}

func doMailDeleteSingle(mp mail.Provider, rec events.Recorder, id string, stdout, stderr io.Writer) int {
	return doMailDeleteSingleJSON(mp, rec, id, false, stdout, stderr)
}

func doMailDeleteSingleJSON(mp mail.Provider, rec events.Recorder, id string, jsonOut bool, stdout, stderr io.Writer) int {
	if err := mp.Delete(id); err != nil {
		if errors.Is(err, mail.ErrAlreadyArchived) {
			if jsonOut {
				return writeCLIJSONLineOrExit(stdout, stderr, "gc mail delete", mailActionResult{SchemaVersion: "1", OK: true, Command: "mail.delete", Action: "delete", ID: id, IDs: []string{id}, Count: intRef(0), AlreadyDone: true})
			}
			fmt.Fprintf(stdout, "Already deleted %s\n", id) //nolint:errcheck // best-effort stdout
			return 0
		}
		telemetry.RecordMailOp(context.Background(), "delete", err)
		fmt.Fprintf(stderr, "gc mail delete: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	telemetry.RecordMailOp(context.Background(), "delete", nil)
	rec.Record(events.Event{
		Type:    events.MailDeleted,
		Actor:   eventActor(),
		Subject: id,
		Payload: mailEventPayload(nil),
	})
	if jsonOut {
		return writeCLIJSONLineOrExit(stdout, stderr, "gc mail delete", mailActionResult{SchemaVersion: "1", OK: true, Command: "mail.delete", Action: "delete", ID: id, IDs: []string{id}, Count: intRef(1)})
	}
	fmt.Fprintf(stdout, "Deleted message %s\n", id) //nolint:errcheck // best-effort stdout
	return 0
}

func doMailDeleteMany(mp mail.Provider, rec events.Recorder, ids []string, stdout, stderr io.Writer) int {
	return doMailDeleteManyJSON(mp, rec, ids, false, stdout, stderr)
}

func doMailDeleteManyJSON(mp mail.Provider, rec events.Recorder, ids []string, jsonOut bool, stdout, stderr io.Writer) int {
	results, err := mp.DeleteMany(ids)
	if err != nil {
		telemetry.RecordMailOp(context.Background(), "delete", err)
		fmt.Fprintf(stderr, "gc mail delete: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	exit := 0
	deleted := 0
	already := 0
	for _, r := range results {
		switch {
		case r.Err == nil:
			deleted++
			telemetry.RecordMailOp(context.Background(), "delete", nil)
			rec.Record(events.Event{
				Type:    events.MailDeleted,
				Actor:   eventActor(),
				Subject: r.ID,
				Payload: mailEventPayload(nil),
			})
			if !jsonOut {
				fmt.Fprintf(stdout, "Deleted message %s\n", r.ID) //nolint:errcheck // best-effort stdout
			}
		case errors.Is(r.Err, mail.ErrAlreadyArchived):
			already++
			if !jsonOut {
				fmt.Fprintf(stdout, "Already deleted %s\n", r.ID) //nolint:errcheck // best-effort stdout
			}
		default:
			telemetry.RecordMailOp(context.Background(), "delete", r.Err)
			fmt.Fprintf(stderr, "gc mail delete %s: %v\n", r.ID, r.Err) //nolint:errcheck // best-effort stderr
			exit = 1
		}
	}
	if jsonOut && exit == 0 {
		return writeCLIJSONLineOrExit(stdout, stderr, "gc mail delete", mailActionResult{SchemaVersion: "1", OK: true, Command: "mail.delete", Action: "delete", IDs: ids, Count: intRef(deleted), AlreadyDone: already == len(ids)})
	}
	return exit
}

func cmdMailThreadWithJSON(args []string, jsonOut bool, stdout, stderr io.Writer) int {
	mp, code := openCityMailProvider(stderr, "gc mail thread")
	if mp == nil {
		return code
	}
	return doMailThreadWithJSON(mp, args, jsonOut, stdout, stderr)
}

// doMailThread shows all messages in a thread.
func doMailThread(mp mail.Provider, args []string, stdout, stderr io.Writer) int {
	return doMailThreadWithJSON(mp, args, false, stdout, stderr)
}

func doMailThreadWithJSON(mp mail.Provider, args []string, jsonOut bool, stdout, stderr io.Writer) int {
	if len(args) < 1 {
		fmt.Fprintln(stderr, "gc mail thread: missing thread or message ID") //nolint:errcheck // best-effort stderr
		return 1
	}
	id := strings.TrimSpace(args[0])
	if id == "" {
		fmt.Fprintln(stderr, "gc mail thread: missing thread or message ID") //nolint:errcheck // best-effort stderr
		return 1
	}

	msgs, err := mp.Thread(id)
	if err != nil {
		fmt.Fprintf(stderr, "gc mail thread: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	if msgs == nil {
		msgs = []mail.Message{}
	}

	if jsonOut {
		if err := writeCLIJSONLine(stdout, mailThreadJSONResult{
			SchemaVersion: "1",
			ThreadID:      canonicalMailThreadID(id, msgs),
			Messages:      msgs,
		}); err != nil {
			fmt.Fprintf(stderr, "gc mail thread: %v\n", err) //nolint:errcheck
			return 1
		}
		return 0
	}

	if len(msgs) == 0 {
		fmt.Fprintf(stdout, "No messages in thread %s\n", id) //nolint:errcheck // best-effort stdout
		return 0
	}

	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tFROM\tTO\tSUBJECT\tSENT\tREAD") //nolint:errcheck // best-effort stdout
	for _, m := range msgs {
		readStr := " "
		if m.Read {
			readStr = "✓"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", m.ID, m.From, m.To, m.Subject, //nolint:errcheck // best-effort stdout
			m.CreatedAt.Format("2006-01-02 15:04"), readStr)
	}
	tw.Flush() //nolint:errcheck // best-effort stdout
	return 0
}

func canonicalMailThreadID(fallback string, msgs []mail.Message) string {
	for _, msg := range msgs {
		if strings.TrimSpace(msg.ThreadID) != "" {
			return msg.ThreadID
		}
	}
	return fallback
}

func cmdMailCountWithJSON(args []string, jsonOut bool, stdout, stderr io.Writer) int {
	cityPath, err := resolveCity()
	if err != nil {
		return doMailCountFallback(args, jsonOut, stdout, stderr)
	}
	c, reason := mailCountAPIClient(cityPath)
	return routeMailCount(cityPath, args, c, reason, jsonOut, stdout, stderr)
}

// mailCountAPIClient returns (client, "") when the API path is available,
// or (nil, reason) when the caller should fall back. Indirected through a
// var so tests inject a client pointed at httptest.Server.
var mailCountAPIClient = func(cityPath string) (*api.Client, string) {
	if c := apiClient(cityPath); c != nil {
		return c, ""
	}
	return nil, apiClientFallbackReason(cityPath)
}

// routeMailCount dispatches `mail count` to the supervisor API when a
// controller is up; otherwise falls back to the local mail-provider path.
// The API route first resolves the target the way the local route does and
// asks the supervisor about that mailbox (resolveMailAPITarget), so both
// routes print and count the same recipient. A target that does not resolve
// takes the local path, which reports the resolver's error.
// Emits exactly one route=... log line per exit path (gated on GC_DEBUG).
func routeMailCount(_ string, args []string, c *api.Client, nilReason string, jsonOut bool, stdout, stderr io.Writer) int {
	var at mailAPITarget
	if c != nil {
		var ok bool
		if at, ok = resolveMailAPITarget(args); !ok {
			c, nilReason = nil, mailRouteReasonRecipientUnresolved
		} else {
			logMailTargetUnverified(stderr, "gc mail count", at)
		}
	}
	var cr api.CachedRead[api.MailCountView]
	return routeRead(c, "mail count", nilReason, stderr,
		func() error {
			var err error
			if cr, err = c.CountMail(at.identity, ""); err != nil {
				return err
			}
			if mailCountHasPartial(cr.Body) {
				return errorAfterFetch{Detail: mailCountPartialErrorDetail(cr.Body)}
			}
			return nil
		},
		func() int {
			if code := writeMailCountResult(at.target, cr.Body.Total, cr.Body.Unread, jsonOut, stdout, stderr); code != 0 || jsonOut {
				return code
			}
			writeCacheAgeFooter(stderr, cr.AgeSeconds, cr.Refresh)
			return 0
		},
		func() int { return doMailCountFallback(args, jsonOut, stdout, stderr) },
	)
}

// writeMailCountResult prints a `gc mail count` result for target on either
// route: the JSON object, or the "N total, M unread for <mailbox>" line.
func writeMailCountResult(target resolvedMailTarget, total, unread int, jsonOut bool, stdout, stderr io.Writer) int {
	if jsonOut {
		if err := writeCLIJSONLine(stdout, mailCountJSONResult{
			SchemaVersion: "1",
			Recipient:     target.display,
			Recipients:    jsonRecipients(target),
			Total:         total,
			Unread:        unread,
		}); err != nil {
			fmt.Fprintf(stderr, "gc mail count: %v\n", err) //nolint:errcheck
			return 1
		}
		return 0
	}
	fmt.Fprintf(stdout, "%d total, %d unread for %s\n", total, unread, target.display) //nolint:errcheck // best-effort stdout
	return 0
}

// doMailCountFallback is the direct-bd path for `gc mail count`.
func doMailCountFallback(args []string, jsonOut bool, stdout, stderr io.Writer) int {
	mp, code := openCityMailProvider(stderr, "gc mail count")
	if mp == nil {
		return code
	}

	target, ok := resolveMailTargetFromArgs(args, stderr, "gc mail count")
	if !ok {
		return 1
	}

	return doMailCountTargetWithJSON(mp, target, jsonOut, stdout, stderr)
}

// doMailCount displays total/unread message counts.
func doMailCount(mp mail.Provider, recipient string, stdout, stderr io.Writer) int {
	return doMailCountTarget(mp, resolvedMailTarget{display: recipient, recipients: []string{recipient}}, stdout, stderr)
}

func doMailCountTarget(mp mail.Provider, target resolvedMailTarget, stdout, stderr io.Writer) int {
	return doMailCountTargetWithJSON(mp, target, false, stdout, stderr)
}

// doMailCountTargetWithJSON counts the target's mail. A target resolved from
// its own session bead is counted from its session inbox
// (sessionInboxForTarget), the mailbox every other self-read and the API's
// count answer from; any other target or provider is counted recipient by
// recipient.
func doMailCountTargetWithJSON(mp mail.Provider, target resolvedMailTarget, jsonOut bool, stdout, stderr io.Writer) int {
	var total, unread int
	inbox, fromInbox, err := sessionInboxForTarget(mp, target)
	if fromInbox {
		if err == nil {
			total, unread = inbox.Counts()
		}
	} else if counter, ok := mp.(multiRecipientMailCounter); ok {
		total, unread, err = counter.CountRecipients(target.recipients)
	} else {
		total, unread, err = collectMailCounts(mp.Count, target.recipients)
	}
	if err != nil {
		fmt.Fprintf(stderr, "gc mail count: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	return writeMailCountResult(target, total, unread, jsonOut, stdout, stderr)
}

func jsonRecipients(target resolvedMailTarget) []string {
	if len(target.recipients) == 0 {
		return []string{}
	}
	return append([]string(nil), target.recipients...)
}

// printMessage displays a message's full details.
func printMessage(m mail.Message, stdout io.Writer) {
	w := func(s string) { fmt.Fprintln(stdout, s) } //nolint:errcheck // best-effort stdout
	w(fmt.Sprintf("ID:       %s", m.ID))
	w(fmt.Sprintf("From:     %s", m.From))
	w(fmt.Sprintf("To:       %s", m.To))
	if m.Subject != "" {
		w(fmt.Sprintf("Subject:  %s", m.Subject))
	}
	w(fmt.Sprintf("Sent:     %s", m.CreatedAt.Format("2006-01-02 15:04:05")))
	if m.Body != "" {
		w(fmt.Sprintf("Body:     %s", m.Body))
	}
}

// truncate shortens s to n characters, appending "..." if truncated.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-3] + "..."
}

// mailEventRig returns the rig name for mail event payloads.
// Reads GC_RIG (set for agents running in rig context).
func mailEventRig() string {
	return os.Getenv("GC_RIG")
}

// mailEventPayload builds a JSON payload for mail events so SSE consumers
// (e.g. dashboard clients) can route updates to the correct rig.
// For sent/replied events, pass the full message; for state changes pass nil.
func mailEventPayload(msg *mail.Message) json.RawMessage {
	m := map[string]any{"rig": mailEventRig()}
	if msg != nil {
		m["message"] = msg
	}
	b, _ := json.Marshal(m)
	return b
}
