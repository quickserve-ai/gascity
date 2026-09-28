package api

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/api/apierr"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
	"github.com/gastownhall/gascity/internal/telemetry"
)

// defaultMailReadDeadline bounds a mail store read on the server (list, get,
// count, thread). It must stay strictly shorter than mailReadClientTimeout
// (25s vs 30s) so a typed store_slow problem detail reaches the CLI before the
// client gives up on the transport; TestMailReadDeadlineShorterThanClientTimeout
// enforces the ordering. It was 8s until ga-x49mfh: a hub's mail list query
// measured 7.4-8.4s over the API on 2026-09-15/16, so 8s failed ~92% of
// cross-town mailbox reads (~1,400 of ~1,530) with store_slow.
const defaultMailReadDeadline = 25 * time.Second

// mailReadDeadline is the live server deadline; tests shorten it.
var mailReadDeadline = defaultMailReadDeadline

type mailReadTimeoutError struct {
	d time.Duration
}

func (e *mailReadTimeoutError) Error() string {
	return fmt.Sprintf("%s: mail read timed out after %s", StoreSlowErrorCode, e.d)
}

type mailReadResult[T any] struct {
	value T
	err   error
}

type mailReadCounts struct {
	Total  int
	Unread int
}

type mailGetResult struct {
	Message mail.Message
	Rig     string
	Found   bool
}

type mailProviderReadResult[T any] struct {
	name  string
	value T
	err   error
}

// withMailReadDeadline bounds mail store reads whose provider interface has
// no context parameter. If the deadline fires, the provider goroutine may keep
// running until the store call returns; its result is discarded through the
// buffered channel.
func withMailReadDeadline[T any](ctx context.Context, fn func() (T, error)) (T, error) {
	var zero T
	deadline := mailReadDeadline
	if deadline <= 0 {
		return fn()
	}
	ch := make(chan mailReadResult[T], 1)
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				ch <- mailReadResult[T]{err: fmt.Errorf("mail provider read panicked: %v", recovered)}
			}
		}()
		value, err := fn()
		ch <- mailReadResult[T]{value: value, err: err}
	}()
	timer := time.NewTimer(deadline)
	defer timer.Stop()
	select {
	case res := <-ch:
		return res.value, res.err
	case <-ctx.Done():
		return zero, ctx.Err()
	case <-timer.C:
		return zero, &mailReadTimeoutError{d: deadline}
	}
}

// withMailProviderReadDeadline runs aggregate provider reads under one shared
// deadline, keeping all-rig API responses inside the API client's timeout.
func withMailProviderReadDeadline[T any](ctx context.Context, providers map[string]mail.Provider, fn func(mail.Provider) (T, error)) []mailProviderReadResult[T] {
	names := sortedProviderNames(providers)
	if len(names) == 0 {
		return nil
	}

	ch := make(chan mailProviderReadResult[T], len(names))
	for _, name := range names {
		name := name
		provider := providers[name]
		go func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					ch <- mailProviderReadResult[T]{name: name, err: fmt.Errorf("mail provider read panicked: %v", recovered)}
				}
			}()
			value, err := fn(provider)
			ch <- mailProviderReadResult[T]{name: name, value: value, err: err}
		}()
	}

	results := make(map[string]mailReadResult[T], len(names))
	pending := make(map[string]struct{}, len(names))
	for _, name := range names {
		pending[name] = struct{}{}
	}

	deadline := mailReadDeadline
	var timer *time.Timer
	var timeout <-chan time.Time
	if deadline > 0 {
		timer = time.NewTimer(deadline)
		defer timer.Stop()
		timeout = timer.C
	}

	for len(pending) > 0 {
		select {
		case res := <-ch:
			if _, ok := pending[res.name]; !ok {
				continue
			}
			delete(pending, res.name)
			results[res.name] = mailReadResult[T]{value: res.value, err: res.err}
		case <-ctx.Done():
			var zero T
			for _, name := range names {
				if _, ok := pending[name]; ok {
					results[name] = mailReadResult[T]{value: zero, err: ctx.Err()}
				}
			}
			return orderedMailProviderReadResults(names, results)
		case <-timeout:
			var zero T
			for _, name := range names {
				if _, ok := pending[name]; ok {
					results[name] = mailReadResult[T]{value: zero, err: &mailReadTimeoutError{d: deadline}}
				}
			}
			return orderedMailProviderReadResults(names, results)
		}
	}

	return orderedMailProviderReadResults(names, results)
}

func orderedMailProviderReadResults[T any](names []string, results map[string]mailReadResult[T]) []mailProviderReadResult[T] {
	ordered := make([]mailProviderReadResult[T], 0, len(names))
	for _, name := range names {
		res := results[name]
		ordered = append(ordered, mailProviderReadResult[T]{name: name, value: res.value, err: res.err})
	}
	return ordered
}

func mailReadAPIError(err error) error {
	var timeoutErr *mailReadTimeoutError
	if errors.As(err, &timeoutErr) {
		return apierr.ServiceUnavailable.Msg(timeoutErr.Error())
	}
	return apierr.Internal.Msg(err.Error())
}

func allMailProvidersFailedError(partialErrs []string, storeSlow bool) error {
	detail := "all mail providers failed: " + strings.Join(partialErrs, "; ")
	if storeSlow {
		detail = "store_slow: " + detail
	}
	return apierr.ServiceUnavailable.Msg(detail)
}

// mailKeysetBody assembles a mail list page: one deterministic
// (created_at DESC, id DESC) total order (within-provider store order is
// nondeterministic), the contiguous page suffix strictly after the keyset
// boundary, and a continuation cursor whenever the response is truncated —
// cursor-less requests previously truncated silently, making the remainder
// unfetchable (the #3208 defect class the bead list already fixed).
func mailKeysetBody(msgs []mail.Message, seek *keysetKey, limit int, partial bool, partialErrs []string) MailListBody {
	msgKey := func(m mail.Message) keysetKey { return keysetKey{CreatedAt: m.CreatedAt, ID: m.ID} }
	sortKeysetDesc(msgs, msgKey)
	page, total, hasMore := resolveKeysetPage(msgs, msgKey, seek, limit)
	next := mintKeysetNextCursor(page, msgKey, hasMore)
	if page == nil {
		page = []mail.Message{}
	}
	return MailListBody{Items: page, Total: total, NextCursor: next, Partial: partial, PartialErrors: partialErrs}
}

// humaHandleMailList is the Huma-typed handler for GET /v0/mail.
func (s *Server) humaHandleMailList(ctx context.Context, input *MailListInput) (*MailListOutput, error) {
	bp := input.toBlockingParams()
	if bp.isBlocking() {
		waitForChange(ctx, s.state.EventProvider(), bp)
	}
	index := s.latestIndex()

	work := s.state.Stores().Work()
	if err := cacheLiveOr503(work); err != nil {
		return nil, err
	}

	limit := defaultPaginationLimit
	if input.Limit > 0 {
		limit = input.Limit
		if limit > maxPaginationLimit {
			limit = maxPaginationLimit
		}
	}
	seek, err := keysetSeek(input.Cursor)
	if err != nil {
		return nil, err
	}

	query := s.resolveMailQueryWithContext(ctx, input.Agent)
	status := input.Status
	rig := input.Rig
	freshness := cacheAgeSeconds(work)

	switch status {
	case "", "unread":
		if rig != "" {
			mp := s.state.MailProvider(rig)
			if mp == nil {
				return &MailListOutput{
					Index:        index,
					CacheAgeS:    freshness.ageS,
					CacheRefresh: freshness.refresh,
					Body:         MailListBody{Items: []mail.Message{}, Total: 0},
				}, nil
			}
			msgs, err := withMailReadDeadline(ctx, func() ([]mail.Message, error) {
				return mailInboxForQuery(mp, query)
			})
			if err != nil {
				return nil, mailReadAPIError(err)
			}
			if msgs == nil {
				msgs = []mail.Message{}
			}
			msgs = tagRig(msgs, rig)
			return &MailListOutput{
				Index:        index,
				CacheAgeS:    freshness.ageS,
				CacheRefresh: freshness.refresh,
				Body:         mailKeysetBody(msgs, seek, limit, false, nil),
			}, nil
		}

		providers := s.state.MailProviders()
		var allMsgs []mail.Message
		var partialErrs []string
		partialStoreSlow := false
		for _, res := range withMailProviderReadDeadline(ctx, providers, func(provider mail.Provider) ([]mail.Message, error) {
			return mailInboxForQuery(provider, query)
		}) {
			if res.err != nil {
				var timeoutErr *mailReadTimeoutError
				partialStoreSlow = partialStoreSlow || errors.As(res.err, &timeoutErr)
				partialErrs = append(partialErrs, "mail provider "+res.name+": "+res.err.Error())
				continue
			}
			allMsgs = append(allMsgs, tagRig(res.value, res.name)...)
		}
		if len(partialErrs) == len(providers) && len(providers) > 0 {
			return nil, allMailProvidersFailedError(partialErrs, partialStoreSlow)
		}
		if allMsgs == nil {
			allMsgs = []mail.Message{}
		}
		return &MailListOutput{
			Index:        index,
			CacheAgeS:    freshness.ageS,
			CacheRefresh: freshness.refresh,
			Body:         mailKeysetBody(allMsgs, seek, limit, len(partialErrs) > 0, partialErrs),
		}, nil

	case "all":
		if rig != "" {
			mp := s.state.MailProvider(rig)
			if mp == nil {
				return &MailListOutput{
					Index:        index,
					CacheAgeS:    freshness.ageS,
					CacheRefresh: freshness.refresh,
					Body:         MailListBody{Items: []mail.Message{}, Total: 0},
				}, nil
			}
			msgs, err := withMailReadDeadline(ctx, func() ([]mail.Message, error) {
				return mailAllForQuery(mp, query)
			})
			if err != nil {
				return nil, mailReadAPIError(err)
			}
			if msgs == nil {
				msgs = []mail.Message{}
			}
			msgs = tagRig(msgs, rig)
			return &MailListOutput{
				Index:        index,
				CacheAgeS:    freshness.ageS,
				CacheRefresh: freshness.refresh,
				Body:         mailKeysetBody(msgs, seek, limit, false, nil),
			}, nil
		}

		providers := s.state.MailProviders()
		var allMsgs []mail.Message
		var partialErrs []string
		partialStoreSlow := false
		for _, res := range withMailProviderReadDeadline(ctx, providers, func(provider mail.Provider) ([]mail.Message, error) {
			return mailAllForQuery(provider, query)
		}) {
			if res.err != nil {
				var timeoutErr *mailReadTimeoutError
				partialStoreSlow = partialStoreSlow || errors.As(res.err, &timeoutErr)
				partialErrs = append(partialErrs, "mail provider "+res.name+": "+res.err.Error())
				continue
			}
			allMsgs = append(allMsgs, tagRig(res.value, res.name)...)
		}
		if len(partialErrs) == len(providers) && len(providers) > 0 {
			return nil, allMailProvidersFailedError(partialErrs, partialStoreSlow)
		}
		if allMsgs == nil {
			allMsgs = []mail.Message{}
		}
		return &MailListOutput{
			Index:        index,
			CacheAgeS:    freshness.ageS,
			CacheRefresh: freshness.refresh,
			Body:         mailKeysetBody(allMsgs, seek, limit, len(partialErrs) > 0, partialErrs),
		}, nil

	default:
		return nil, apierr.InvalidRequest.Msg("unsupported status filter: " + status + "; supported: unread, all")
	}
}

// humaHandleMailGet is the Huma-typed handler for GET /v0/mail/{id}.
func (s *Server) humaHandleMailGet(ctx context.Context, input *MailGetInput) (*IndexOutput[mail.Message], error) {
	index := s.latestIndex()
	work := s.state.Stores().Work()
	if err := cacheLiveOr503(work); err != nil {
		return nil, err
	}
	id := input.ID
	rig := input.Rig
	result, err := withMailReadDeadline(ctx, func() (mailGetResult, error) {
		mp, resolvedRig, err := s.findMailProviderForMessage(id, rig)
		if err != nil {
			return mailGetResult{}, err
		}
		if mp == nil {
			return mailGetResult{}, nil
		}
		msg, err := mp.Get(id)
		if err != nil {
			return mailGetResult{}, err
		}
		return mailGetResult{Message: msg, Rig: resolvedRig, Found: true}, nil
	})
	if err != nil {
		if errors.Is(err, mail.ErrNotFound) {
			return nil, apierr.MailNotFound.Msg(err.Error())
		}
		return nil, mailReadAPIError(err)
	}
	if !result.Found {
		return nil, apierr.MailNotFound.Msg("message " + id + " not found")
	}
	result.Message.Rig = result.Rig
	freshness := cacheAgeSeconds(work)
	return &IndexOutput[mail.Message]{
		Index:        index,
		CacheAgeS:    freshness.ageS,
		CacheRefresh: freshness.refresh,
		Body:         result.Message,
	}, nil
}

// mailWriteResult is what send-mail and reply-mail cache under an
// Idempotency-Key: the message, and whether its write was UNCONFIRMED. Caching
// the unconfirmed outcome (rather than failing the closure) is what keeps the
// reservation, so a same-key retry replays the 202 instead of writing a second
// copy of a message that may already have landed (ga-nee27h).
type mailWriteResult struct {
	msg         mail.Message
	unconfirmed bool
}

// output wraps the result in the send/reply envelope: 202 for an unconfirmed
// write, 201 for a verified one.
func (r mailWriteResult) output(index uint64) *MailWriteOutput {
	status := http.StatusCreated
	if r.unconfirmed {
		status = http.StatusAccepted
	}
	return &MailWriteOutput{Status: status, Index: index, Body: r.msg}
}

// unconfirmedMailWrite reports whether err is an UNCONFIRMED write (the store
// said created, the read-back did not complete) and, if so, the message that
// may have landed, built from what the caller asked for plus the ID the store
// minted. Store-derived fields (created_at, thread_id) are absent: nothing
// could be read back to fill them.
func unconfirmedMailWrite(err error, msg mail.Message) (mailWriteResult, bool) {
	id, ok := mail.UnconfirmedMessageID(err)
	if !ok {
		return mailWriteResult{}, false
	}
	msg.ID = id
	return mailWriteResult{msg: msg, unconfirmed: true}, true
}

// logUnconfirmedMailWrite leaves a server-side trace of an unconfirmed write,
// which the 202 otherwise reports only to the caller.
func logUnconfirmedMailWrite(op, id string, err error) {
	log.Printf("mail %s %s: DELIVERY UNCONFIRMED (answered 202; check storage with %q before any re-send): %v", op, id, "GC_NO_API=1 gc mail peek "+id, err)
}

// mailWriteError turns a failed mail write into its API error. An UNCONFIRMED
// write never reaches here from send/reply (they answer 202, ga-nee27h); the
// branch stays so any other caller keeps naming the message ID and warning
// against a blind retry, because the message may have landed and a blind
// retry sends a duplicate. A LOST write (verified absent) is a 500 with the registered code
// mail-not-persisted.
func mailWriteError(err error) error {
	if id, ok := mail.UnconfirmedMessageID(err); ok {
		// Not "GET it": this API's read of a just-created bead can be served
		// by the cache that absorbed the create, which answers 200 whether or
		// not the row landed. GC_NO_API=1 gc mail peek reads storage, wisps
		// included, without the cache (gc bd show does not read the wisp tier).
		return apierr.Internal.Msg("mail_unconfirmed: message " + id + " may have landed but could not be read back; check storage with \"GC_NO_API=1 gc mail peek " + id + "\" on the city that served this request before retrying (this API's GET may be answered from cache), a blind retry may send a duplicate: " + err.Error())
	}
	if errors.Is(err, beadmail.ErrNotPersisted) {
		// Verified absent: the message did not land, so a re-send is right. The
		// registered code lets a remote client give the local verdict (ga-th31cy).
		return apierr.MailNotPersisted.Msg(err.Error())
	}
	return apierr.Internal.Msg(err.Error())
}

// humaHandleMailSend is the Huma-typed handler for POST /v0/mail.
// Body validation (To and Subject required, minLength:"1") is enforced by
// the framework from MailSendInput's struct tags.
func (s *Server) humaHandleMailSend(ctx context.Context, input *MailSendInput) (*MailWriteOutput, error) {
	index := s.latestIndex()
	if err := s.refuseUnconfiguredMailSender(ctx, input.Body.From); err != nil {
		return nil, err
	}
	resolved, resolveErr := s.resolveMailSendRecipientWithContext(ctx, input.Body.To)
	if resolveErr != nil {
		if errors.Is(resolveErr, errMailNoBeadStore) {
			return nil, apierr.InvalidRequest.Msg(resolveErr.Error())
		}
		return nil, apierr.InvalidRequest.Msg(resolveErr.Error())
	}

	mp := s.findMailProvider(input.Body.Rig)
	if mp == nil {
		return nil, apierr.InvalidRequest.Msg("no mail provider available")
	}

	// A message that crosses cities stores this city's sender city-qualified
	// so the recipient's plain reply resolves back here.
	from := input.Body.From
	if roster := s.mailCityRoster(); roster.Enabled() {
		if kind, _ := roster.ResolveCityAddress(resolved); kind == mail.CityAddressForeign {
			from = roster.QualifySender(from)
		}
	}

	// Idempotency: send at most once per Idempotency-Key. On replay the closure
	// is skipped entirely, so no duplicate Send, telemetry op, or MailSent event
	// fires, and the index cached with the message is returned, not the current
	// head. The helper releases the reservation on a send error, so a LOST
	// write (verified absent) can be re-sent under the same key. An UNCONFIRMED
	// write is NOT an error here: it may have landed, so it is cached as a 202
	// and a same-key retry replays that instead of writing a second copy.
	res, err := withIndexedIdempotency(s.idem, "/v0/mail", input.IdempotencyKey, input.Body, index,
		func() (mailWriteResult, error) {
			sent, sendErr := mp.Send(from, resolved, input.Body.Subject, input.Body.Body)
			telemetry.RecordMailOp(ctx, "send", sendErr)
			if sendErr != nil {
				// No MailSent event for an unconfirmed write: the event log
				// would record a delivery nobody could confirm. The CLI send
				// path records none for it either.
				if unc, ok := unconfirmedMailWrite(sendErr, mail.Message{
					From: from, To: resolved, Subject: input.Body.Subject, Body: input.Body.Body, Rig: input.Body.Rig,
				}); ok {
					logUnconfirmedMailWrite("send", unc.msg.ID, sendErr)
					return unc, nil
				}
				return mailWriteResult{}, mailWriteError(sendErr)
			}
			sent.Rig = input.Body.Rig
			s.recordMailEvent(events.MailSent, sent.From, sent.ID, input.Body.Rig, &sent)
			return mailWriteResult{msg: sent}, nil
		})
	if err != nil {
		return nil, err
	}

	return res.Body.output(res.Index), nil
}

// humaHandleMailCount is the Huma-typed handler for GET /v0/mail/count.
func (s *Server) humaHandleMailCount(ctx context.Context, input *MailCountInput) (*MailCountOutput, error) {
	work := s.state.Stores().Work()
	if err := cacheLiveOr503(work); err != nil {
		return nil, err
	}
	query := s.resolveMailQueryWithContext(ctx, input.Agent)
	rig := input.Rig
	freshness := cacheAgeSeconds(work)

	if rig != "" {
		mp := s.state.MailProvider(rig)
		if mp == nil {
			resp := &MailCountOutput{CacheAgeS: freshness.ageS, CacheRefresh: freshness.refresh}
			resp.Body.Total = 0
			resp.Body.Unread = 0
			return resp, nil
		}
		counts, err := withMailReadDeadline(ctx, func() (mailReadCounts, error) {
			total, unread, err := mailCountForQuery(mp, query)
			return mailReadCounts{Total: total, Unread: unread}, err
		})
		if err != nil {
			return nil, mailReadAPIError(err)
		}
		resp := &MailCountOutput{CacheAgeS: freshness.ageS, CacheRefresh: freshness.refresh}
		resp.Body.Total = counts.Total
		resp.Body.Unread = counts.Unread
		return resp, nil
	}

	// Aggregate across all rigs (deduplicated by provider identity).
	// Fail-open: one bad provider turns into partial_errors, 503 only
	// when every provider fails — matches humaHandleMailList.
	providers := s.state.MailProviders()
	var totalAll, unreadAll int
	var partialErrs []string
	partialStoreSlow := false
	for _, res := range withMailProviderReadDeadline(ctx, providers, func(provider mail.Provider) (mailReadCounts, error) {
		total, unread, err := mailCountForQuery(provider, query)
		return mailReadCounts{Total: total, Unread: unread}, err
	}) {
		if res.err != nil {
			var timeoutErr *mailReadTimeoutError
			partialStoreSlow = partialStoreSlow || errors.As(res.err, &timeoutErr)
			partialErrs = append(partialErrs, "mail provider "+res.name+": "+res.err.Error())
			continue
		}
		totalAll += res.value.Total
		unreadAll += res.value.Unread
	}
	if len(partialErrs) == len(providers) && len(providers) > 0 {
		return nil, allMailProvidersFailedError(partialErrs, partialStoreSlow)
	}
	resp := &MailCountOutput{CacheAgeS: freshness.ageS, CacheRefresh: freshness.refresh}
	resp.Body.Total = totalAll
	resp.Body.Unread = unreadAll
	resp.Body.Partial = len(partialErrs) > 0
	resp.Body.PartialErrors = partialErrs
	return resp, nil
}

// humaHandleMailThread is the Huma-typed handler for GET /v0/mail/thread/{id}.
func (s *Server) humaHandleMailThread(ctx context.Context, input *MailThreadInput) (*MailListOutput, error) {
	index := s.latestIndex()
	threadID := input.ID
	rig := input.Rig

	if rig != "" {
		mp := s.state.MailProvider(rig)
		if mp == nil {
			return nil, apierr.RigNotFound.Msg("rig " + rig + " not found")
		}
		msgs, err := withMailReadDeadline(ctx, func() ([]mail.Message, error) {
			return mp.Thread(threadID)
		})
		if err != nil {
			return nil, mailReadAPIError(err)
		}
		if msgs == nil {
			msgs = []mail.Message{}
		}
		msgs = tagRig(msgs, rig)
		return &MailListOutput{
			Index: index,
			Body:  MailListBody{Items: msgs, Total: len(msgs)},
		}, nil
	}

	// Aggregate thread messages across all providers.
	// Fail-open: one bad provider returns partial+errors, 503 only when
	// every provider fails — matches humaHandleMailList.
	providers := s.state.MailProviders()
	var allMsgs []mail.Message
	var partialErrs []string
	partialStoreSlow := false
	for _, res := range withMailProviderReadDeadline(ctx, providers, func(provider mail.Provider) ([]mail.Message, error) {
		return provider.Thread(threadID)
	}) {
		if res.err != nil {
			var timeoutErr *mailReadTimeoutError
			partialStoreSlow = partialStoreSlow || errors.As(res.err, &timeoutErr)
			partialErrs = append(partialErrs, "mail provider "+res.name+": "+res.err.Error())
			continue
		}
		allMsgs = append(allMsgs, tagRig(res.value, res.name)...)
	}
	if len(partialErrs) == len(providers) && len(providers) > 0 {
		return nil, allMailProvidersFailedError(partialErrs, partialStoreSlow)
	}
	if allMsgs == nil {
		allMsgs = []mail.Message{}
	}
	return &MailListOutput{
		Index: index,
		Body:  MailListBody{Items: allMsgs, Total: len(allMsgs), Partial: len(partialErrs) > 0, PartialErrors: partialErrs},
	}, nil
}

// humaHandleMailRead is the Huma-typed handler for POST /v0/mail/{id}/read.
func (s *Server) humaHandleMailRead(ctx context.Context, input *MailReadInput) (*OKResponse, error) {
	id := input.ID
	rig := input.Rig
	mp, resolvedRig, err := s.findMailProviderForMessage(id, rig)
	if err != nil {
		return nil, apierr.Internal.Msg(err.Error())
	}
	if mp == nil {
		return nil, apierr.MailNotFound.Msg("message " + id + " not found")
	}
	if err := mp.MarkRead(id); err != nil {
		telemetry.RecordMailOp(ctx, "mark_read", err)
		return nil, apierr.Internal.Msg(err.Error())
	}
	telemetry.RecordMailOp(ctx, "mark_read", nil)
	if err := waitForMailReadState(ctx, mp, id, true); err != nil {
		return nil, apierr.Internal.Msg(err.Error())
	}
	s.recordMailEvent(events.MailMarkedRead, "api", id, resolvedRig, nil)
	resp := &OKResponse{}
	resp.Body.Status = "read"
	return resp, nil
}

// humaHandleMailMarkUnread is the Huma-typed handler for POST /v0/mail/{id}/mark-unread.
func (s *Server) humaHandleMailMarkUnread(ctx context.Context, input *MailMarkUnreadInput) (*OKResponse, error) {
	id := input.ID
	rig := input.Rig
	mp, resolvedRig, err := s.findMailProviderForMessage(id, rig)
	if err != nil {
		return nil, apierr.Internal.Msg(err.Error())
	}
	if mp == nil {
		return nil, apierr.MailNotFound.Msg("message " + id + " not found")
	}
	if err := mp.MarkUnread(id); err != nil {
		telemetry.RecordMailOp(ctx, "mark_unread", err)
		return nil, apierr.Internal.Msg(err.Error())
	}
	telemetry.RecordMailOp(ctx, "mark_unread", nil)
	if err := waitForMailReadState(ctx, mp, id, false); err != nil {
		return nil, apierr.Internal.Msg(err.Error())
	}
	s.recordMailEvent(events.MailMarkedUnread, "api", id, resolvedRig, nil)
	resp := &OKResponse{}
	resp.Body.Status = "unread"
	return resp, nil
}

func waitForMailReadState(ctx context.Context, mp mail.Provider, id string, want bool) error {
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()

	for {
		msg, err := mp.Get(id)
		if err != nil {
			return err
		}
		if msg.Read == want {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return errors.New("mail read state did not become visible")
		case <-tick.C:
		}
	}
}

// humaHandleMailArchive is the Huma-typed handler for POST /v0/mail/{id}/archive.
func (s *Server) humaHandleMailArchive(ctx context.Context, input *MailArchiveInput) (*OKResponse, error) {
	id := input.ID
	rig := input.Rig
	mp, resolvedRig, err := s.findMailProviderForMessage(id, rig)
	if err != nil {
		return nil, apierr.Internal.Msg(err.Error())
	}
	if mp == nil {
		// Idempotent: archive removes the bead, so a repeat call finds no
		// owning provider. Matches mail.ErrAlreadyArchived at the CLI/provider layer.
		resp := &OKResponse{}
		resp.Body.Status = "archived"
		return resp, nil
	}
	if err := mp.Archive(id); err != nil {
		if errors.Is(err, mail.ErrAlreadyArchived) {
			resp := &OKResponse{}
			resp.Body.Status = "archived"
			return resp, nil
		}
		telemetry.RecordMailOp(ctx, "archive", err)
		return nil, apierr.Internal.Msg(err.Error())
	}
	telemetry.RecordMailOp(ctx, "archive", nil)
	s.recordMailEvent(events.MailArchived, "api", id, resolvedRig, nil)
	resp := &OKResponse{}
	resp.Body.Status = "archived"
	return resp, nil
}

// humaHandleMailReply is the Huma-typed handler for POST /v0/mail/{id}/reply.
func (s *Server) humaHandleMailReply(ctx context.Context, input *MailReplyInput) (*MailWriteOutput, error) {
	index := s.latestIndex()
	id := input.ID
	rig := input.Rig
	if err := s.refuseUnconfiguredMailSender(ctx, input.Body.From); err != nil {
		return nil, err
	}

	// Idempotency: reply at most once per Idempotency-Key. The message ID is
	// folded into the cache path because it lives in the URL, not the body —
	// the same key + body against two different messages must not collide.
	// PathEscape keeps a crafted ID (%2F-encoded slash) from forging the
	// "/reply:" boundary and aliasing another (id, key) pair's scope. The
	// provider lookup stays INSIDE the closure so a replay still succeeds
	// after the original message was archived (the closure is skipped). A
	// replay returns the index cached with the reply, not the current head.
	res, err := withIndexedIdempotency(s.idem, "/v0/mail/"+url.PathEscape(id)+"/reply", input.IdempotencyKey, input.Body, index,
		func() (mailWriteResult, error) {
			mp, resolvedRig, mpErr := s.findMailProviderForMessage(id, rig)
			if mpErr != nil {
				return mailWriteResult{}, apierr.Internal.Msg(mpErr.Error())
			}
			if mp == nil {
				return mailWriteResult{}, apierr.MailNotFound.Msg("message " + id + " not found")
			}

			// A reply into a foreign-origin thread crosses cities: store
			// this city's sender city-qualified so the far side's plain
			// reply resolves back here.
			from := input.Body.From
			if roster := s.mailCityRoster(); roster.Enabled() {
				// Fail closed: without the thread origin the cross-city
				// rules (unknown-city refusal, sender qualification) cannot
				// be applied, and a reply must never cross with a bare sender.
				orig, getErr := mp.Get(id)
				if getErr != nil {
					return mailWriteResult{}, apierr.Internal.Msg("cross_city_origin_unverified: cannot verify thread origin for cross-city rules: " + getErr.Error())
				}
				// A thread whose origin names a city this roster does not
				// know is refused, never written to a literal mailbox nobody
				// polls.
				if refuse := mail.RefuseUnknownCity(mail.ErrUnresolvedCityProbe, orig.From, roster, s.state.Config().LocalAddressPrefixes()); refuse != nil && !errors.Is(refuse, mail.ErrUnresolvedCityProbe) {
					return mailWriteResult{}, apierr.InvalidRequest.Msg("reply origin " + refuse.Error())
				}
				if kind, _ := roster.ResolveCityAddress(orig.From); kind == mail.CityAddressForeign {
					// The one exception to the roster refusal: the
					// thread's peer id already resolved once, so the
					// reply is written; a roster that now disagrees is
					// logged, not obeyed.
					if seatErr := roster.CheckForeignSeat(orig.From); seatErr != nil {
						log.Printf("mail reply %s: warning: roster mismatch for the thread's peer: %s; the reply is written into the existing thread", id, mail.RosterMismatchDetail(seatErr))
					}
					from = roster.QualifySender(from)
				}
			}
			sent, replyErr := mp.Reply(id, from, input.Body.Subject, input.Body.Body)
			telemetry.RecordMailOp(ctx, "reply", replyErr)
			if replyErr != nil {
				// Unconfirmed: 202 and a kept reservation, no MailReplied
				// event — the same contract as send-mail (ga-nee27h).
				if unc, ok := unconfirmedMailWrite(replyErr, mail.Message{
					From: from, Subject: input.Body.Subject, Body: input.Body.Body, ReplyTo: id, Rig: resolvedRig,
				}); ok {
					logUnconfirmedMailWrite("reply", unc.msg.ID, replyErr)
					return unc, nil
				}
				return mailWriteResult{}, mailWriteError(replyErr)
			}
			sent.Rig = resolvedRig
			s.recordMailEvent(events.MailReplied, sent.From, sent.ID, resolvedRig, &sent)
			return mailWriteResult{msg: sent}, nil
		})
	if err != nil {
		return nil, err
	}

	return res.Body.output(res.Index), nil
}

// humaHandleMailDelete is the Huma-typed handler for DELETE /v0/mail/{id}.
func (s *Server) humaHandleMailDelete(ctx context.Context, input *MailDeleteInput) (*OKResponse, error) {
	id := input.ID
	rig := input.Rig
	mp, resolvedRig, err := s.findMailProviderForMessage(id, rig)
	if err != nil {
		return nil, apierr.Internal.Msg(err.Error())
	}
	if mp == nil {
		// Idempotent: delete removes the bead, so a repeat call finds no
		// owning provider. Matches mail.ErrAlreadyArchived at the CLI/provider layer.
		resp := &OKResponse{}
		resp.Body.Status = "deleted"
		return resp, nil
	}
	if err := mp.Delete(id); err != nil {
		if errors.Is(err, mail.ErrAlreadyArchived) {
			resp := &OKResponse{}
			resp.Body.Status = "deleted"
			return resp, nil
		}
		telemetry.RecordMailOp(ctx, "delete", err)
		return nil, apierr.Internal.Msg(err.Error())
	}
	telemetry.RecordMailOp(ctx, "delete", nil)
	s.recordMailEvent(events.MailDeleted, "api", id, resolvedRig, nil)
	resp := &OKResponse{}
	resp.Body.Status = "deleted"
	return resp, nil
}
