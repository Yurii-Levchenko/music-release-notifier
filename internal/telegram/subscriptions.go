package telegram

import (
	"context"
	"fmt"
	"html"
	"log/slog"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/mymmrac/telego"

	"github.com/Yurii-Levchenko/music-release-notifier/internal/musicbrainz"
	"github.com/Yurii-Levchenko/music-release-notifier/internal/storage"
)

// listPageSize is how many subscriptions fit on one screen with a tappable
// number under each. Twenty numbered buttons is three rows and still scannable.
const listPageSize = 20

// maxListPage bounds a page number before it becomes an OFFSET. Nobody has two
// million subscriptions: a number this large came from a forged callback, and
// multiplying it by listPageSize would overflow into a negative offset that
// Postgres rejects with an error rather than a page.
const maxListPage = 100_000

func clampPage(page int) int {
	switch {
	case page < 0:
		return 0
	case page > maxListPage:
		return maxListPage
	}
	return page
}

// lastPage is the page holding the final item of a list of total rows.
func lastPage(total int) int {
	if total <= 0 {
		return 0
	}
	return (total - 1) / listPageSize
}

// Callback prefixes for subscription actions. The unsubscribe button carries a
// full MBID rather than a handle: "unsub:" plus 36 characters is 42 bytes, well
// inside Telegram's 64-byte cap (SPEC.md C6), so there is no reason to add an
// indirection that could go stale.
const (
	cbSubscribe   = "sub"
	cbUnsubscribe = "unsub"
	cbList        = "list"
	cbStop        = "stop"
)

// SubscriptionStore is the slice of storage the subscription handlers need.
type SubscriptionStore interface {
	Subscribe(ctx context.Context, chatID int64, artist storage.ArtistRef, source string) (created bool, err error)
	Unsubscribe(ctx context.Context, chatID int64, mbid string) (removed bool, err error)
	IsSubscribed(ctx context.Context, chatID int64, mbid string) (bool, error)
	List(ctx context.Context, chatID int64, limit, offset int) (items []storage.Subscription, total int, err error)
	Forget(ctx context.Context, chatID int64) (existed bool, err error)
	UnsubscribeMany(ctx context.Context, chatID int64, mbids []string) (removed int, err error)
	NeedsLinks(ctx context.Context, mbid string, version int) (bool, error)
	SetArtistLinks(ctx context.Context, mbid string, links storage.ArtistLinks, version int) error
}

// handleSubscribe is the Subscribe button on a search card.
func (b *Bot) handleSubscribe(ctx context.Context, cq *telego.CallbackQuery, hash string, index int, log *slog.Logger) {
	candidates, query, ok := b.candidatesFor(ctx, cq, hash, log)
	if !ok {
		return
	}
	if index < 0 || index >= len(candidates) {
		b.answerCallback(ctx, cq.ID, "Цього варіанта вже немає — пошукай ще раз.", log)
		return
	}
	artist := candidates[index]

	created, err := b.subs.Subscribe(ctx, cq.From.ID,
		storage.ArtistRef{MBID: artist.MBID, Name: artist.Name}, "bot")
	if err != nil {
		log.Error("subscribe failed", "mbid", artist.MBID, "err", err)
		b.answerCallback(ctx, cq.ID, "Не вдалося підписатись. Спробуй ще раз.", log)
		return
	}

	if created {
		log.Info("subscribed", "mbid", artist.MBID, "artist", artist.Name)
		b.answerCallback(ctx, cq.ID, "Підписано на "+artist.Name, log)
	} else {
		// Pressing Subscribe twice is normal. Say what is true rather than
		// pretending something happened.
		b.answerCallback(ctx, cq.ID, "Ти вже підписаний на "+artist.Name, log)
	}
	b.refreshCard(ctx, cq, query, candidates, index, hash, true, log)

	// After the card is updated, and off the update loop: both lookups depend on
	// somebody else's server, and nobody is looking at a spinner for them.
	b.runLater(ctx, func(ctx context.Context) {
		lookupCtx, cancel := context.WithTimeout(ctx, linkLookupBudget)
		b.ensureArtistLinks(lookupCtx, artist.MBID, log)
		cancel()

		// Only on a first subscription. Pressing Subscribe again on an artist
		// you already follow should not re-send anything, and the
		// notification's own unique constraint would stop it anyway — but doing
		// the lookup at all would be work for a guaranteed no-op.
		if created {
			b.catchUpOnRecentReleases(ctx, cq.From.ID, artist, log)
		}
	})
}

// catchUpOnRecentReleases sends anything the artist put out in the last few
// days, so that subscribing to somebody who released an album on Friday is
// worth doing on Sunday rather than only from tomorrow's poll onward.
//
// Best effort. A subscription that succeeded must never be reported as failed
// because a courtesy lookup did not work, so every failure here is a log line.
func (b *Bot) catchUpOnRecentReleases(ctx context.Context, chatID int64, artist musicbrainz.Artist, log *slog.Logger) {
	if b.catchUp == nil {
		return
	}

	queued, err := b.catchUp.CatchUp(ctx, chatID, artist.MBID)
	if err != nil {
		log.Warn("catch-up lookup failed", "mbid", artist.MBID, "err", err)
		return
	}
	if queued == 0 {
		// The common case, and deliberately silent: telling somebody
		// "nothing recent" every time they subscribe is noise about a
		// non-event.
		return
	}
	log.Info("queued recent releases for a new subscriber",
		"mbid", artist.MBID, "artist", artist.Name, "queued", queued)
}

// ensureArtistLinks fetches the artist's streaming links once, if they have
// never been looked up.
//
// Best effort by design. A failure here costs the "listen on" row in future
// notifications and nothing else, so it must not turn a successful
// subscription into an error the user sees. links_fetched_at stays null on
// failure, so the next subscribe to the same artist tries again.
func (b *Bot) ensureArtistLinks(ctx context.Context, mbid string, log *slog.Logger) {
	needed, err := b.subs.NeedsLinks(ctx, mbid, musicbrainz.LinksVersion)
	if err != nil {
		log.Warn("could not check artist links", "mbid", mbid, "err", err)
		return
	}
	if !needed {
		return
	}

	links, err := b.search.ArtistLinks(ctx, mbid)
	if err != nil {
		log.Warn("artist link lookup failed", "mbid", mbid, "err", err)
		return
	}

	if err := b.subs.SetArtistLinks(ctx, mbid, storage.ArtistLinks{
		Spotify:    links.Spotify,
		YouTube:    links.YouTube,
		AppleMusic: links.AppleMusic,
		Instagram:  links.Instagram,
	}, musicbrainz.LinksVersion); err != nil {
		log.Warn("could not store artist links", "mbid", mbid, "err", err)
		return
	}

	log.Info("artist links stored", "mbid", mbid,
		"spotify", links.Spotify != "", "youtube", links.YouTube != "",
		"apple_music", links.AppleMusic != "")
}

// handleUnsubscribeFromCard is the Unsubscribe button on a search card.
func (b *Bot) handleUnsubscribeFromCard(ctx context.Context, cq *telego.CallbackQuery, hash string, index int, log *slog.Logger) {
	candidates, query, ok := b.candidatesFor(ctx, cq, hash, log)
	if !ok {
		return
	}
	if index < 0 || index >= len(candidates) {
		b.answerCallback(ctx, cq.ID, "Цього варіанта вже немає — пошукай ще раз.", log)
		return
	}
	artist := candidates[index]

	removed, err := b.subs.Unsubscribe(ctx, cq.From.ID, artist.MBID)
	if err != nil {
		log.Error("unsubscribe failed", "mbid", artist.MBID, "err", err)
		b.answerCallback(ctx, cq.ID, "Не вдалося відписатись. Спробуй ще раз.", log)
		return
	}
	if removed {
		log.Info("unsubscribed", "mbid", artist.MBID, "artist", artist.Name)
		b.answerCallback(ctx, cq.ID, "Відписано від "+artist.Name, log)
	} else {
		b.answerCallback(ctx, cq.ID, "Ти й не був підписаний на "+artist.Name, log)
	}
	b.refreshCard(ctx, cq, query, candidates, index, hash, false, log)
}

// handleUnsubscribeByMBID is a numbered button under /list.
func (b *Bot) handleUnsubscribeByMBID(ctx context.Context, cq *telego.CallbackQuery, mbid string, log *slog.Logger) {
	removed, err := b.subs.Unsubscribe(ctx, cq.From.ID, mbid)
	if err != nil {
		log.Error("unsubscribe failed", "mbid", mbid, "err", err)
		b.answerCallback(ctx, cq.ID, "Не вдалося відписатись. Спробуй ще раз.", log)
		return
	}
	if removed {
		log.Info("unsubscribed", "mbid", mbid)
		b.answerCallback(ctx, cq.ID, "Відписано", log)
	} else {
		b.answerCallback(ctx, cq.ID, "Цієї підписки вже немає", log)
	}
	// Redraw the list in place. Removing an item shifts everything after it, so
	// leaving the old numbering on screen would make the next tap remove the
	// wrong artist.
	b.renderList(ctx, cq, 0, log)
}

// handleList answers /list.
func (b *Bot) handleList(ctx context.Context, chatID int64, log *slog.Logger) {
	items, total, err := b.subs.List(ctx, chatID, listPageSize, 0)
	if err != nil {
		log.Error("list subscriptions failed", "err", err)
		b.reply(ctx, chatID, "Не вдалося прочитати твої підписки. Спробуй ще раз.", log)
		return
	}
	if total == 0 {
		b.reply(ctx, chatID,
			"Ти ще ні на кого не підписаний.\n\n"+
				"Напиши назву виконавця — і натисни <b>Підписатись</b> на картці.", log)
		return
	}

	text, markup := renderList(items, total, 0, newSelection(0, items))
	if _, err := b.client.api.SendMessage(ctx, &telego.SendMessageParams{
		ChatID:             telego.ChatID{ID: chatID},
		Text:               text,
		ParseMode:          telego.ModeHTML,
		ReplyMarkup:        markup,
		LinkPreviewOptions: &telego.LinkPreviewOptions{IsDisabled: true},
	}); err != nil {
		b.handleSendError(ctx, chatID, err, log)
	}
}

// renderList redraws an existing list message at the given page with nothing
// selected. Used after anything that changes the list, since a selection made
// against the old contents no longer means what it did.
func (b *Bot) renderList(ctx context.Context, cq *telego.CallbackQuery, page int, log *slog.Logger) {
	b.renderListWith(ctx, cq, page, nil, log)
}

// renderListWith redraws the list, keeping a selection.
//
// sel is nil for a fresh draw; passing one keeps the ticks across a redraw,
// which is what makes selecting several rows possible at all — every tap
// redraws the whole message.
func (b *Bot) renderListWith(
	ctx context.Context, cq *telego.CallbackQuery, page int,
	sel *selection, log *slog.Logger,
) {
	msg := callbackMessage(cq)
	if msg == nil {
		return
	}
	page = clampPage(page)

	items, total, err := b.subs.List(ctx, cq.From.ID, listPageSize, page*listPageSize)
	if err != nil {
		log.Error("list subscriptions failed", "err", err)
		return
	}

	// The page can be out of range for two reasons: the last item on the last
	// page vanished under the user, or the number came from a forged callback.
	// One clamped re-query covers both. This used to step back a page and
	// recurse, which made the depth equal to the page number: a callback of
	// list:100000000 was a hundred million queries from one tap, on a loop
	// that handles updates one at a time (review 16.09, Security #2).
	if len(items) == 0 && total > 0 && page > 0 {
		page = lastPage(total)
		items, _, err = b.subs.List(ctx, cq.From.ID, listPageSize, page*listPageSize)
		if err != nil {
			log.Error("list subscriptions failed", "err", err)
			return
		}
		// Whatever was ticked referred to a page that no longer exists.
		sel = nil
	}

	drawn := newSelection(page, items)
	if sel != nil {
		drawn = *sel
	}

	var text string
	var markup *telego.InlineKeyboardMarkup
	if total == 0 {
		text = "Ти більше ні на кого не підписаний."
	} else {
		text, markup = renderList(items, total, page, drawn)
	}

	if _, err := b.client.api.EditMessageText(ctx, &telego.EditMessageTextParams{
		ChatID:             telego.ChatID{ID: msg.Chat.ID},
		MessageID:          msg.MessageID,
		Text:               text,
		ParseMode:          telego.ModeHTML,
		ReplyMarkup:        markup,
		LinkPreviewOptions: &telego.LinkPreviewOptions{IsDisabled: true},
	}); err != nil && !isNotModified(err) {
		log.Warn("edit list failed", "err", err)
	}
}

// stopWord is what somebody has to type to delete everything.
//
// A typed word rather than a button, because the two are not equally safe for
// this action. /stop sits in Telegram's command menu, so a mis-tap there
// followed by a mis-tap on a confirm button was two taps away from destroying
// twenty subscriptions somebody spent real time building — and the legitimate
// use of /stop is approximately never. That asymmetry is what justifies making
// it harder rather than faster.
//
// Latin capitals in the prompt, because on a Ukrainian keyboard that already
// takes a deliberate layout switch. Matching is case-insensitive though: the
// barrier is having to type a word at all, and refusing "delete" would only
// make somebody who genuinely means it try three times.
const stopWord = "DELETE"

const (
	// farewellBatch is how many subscriptions are read at a time for the list
	// handed back before deletion.
	farewellBatch = 200

	// maxMessageLen is Telegram's limit for one message. It applies after the
	// markup is parsed, so counting the escaped text only errs on the safe side.
	maxMessageLen = 4096

	// maxFarewellName keeps one absurd name from outgrowing a message by
	// itself. Escaping can make it five times longer, and that still fits.
	maxFarewellName = 300
)

// isStopConfirmation reports whether the argument to /stop is the word.
func isStopConfirmation(args string) bool {
	return strings.EqualFold(strings.TrimSpace(args), stopWord)
}

// handleStop asks before deleting. /stop removes everything and cannot be
// undone, so without the word it only explains what deletion costs.
func (b *Bot) handleStop(ctx context.Context, chatID int64, args string, log *slog.Logger) {
	if isStopConfirmation(args) {
		b.deleteEverything(ctx, chatID, log)
		return
	}

	_, total, err := b.subs.List(ctx, chatID, 1, 0)
	if err != nil {
		log.Error("list subscriptions failed", "err", err)
		b.reply(ctx, chatID, "Не вдалося прочитати твої дані. Спробуй ще раз.", log)
		return
	}

	var what string
	if total == 0 {
		// Still offered. Somebody with no subscriptions may still want their
		// row gone, and Telegram's terms require honoring that (SPEC C30) —
		// the previous version said "nothing to delete" and refused, which
		// was the comment's intent inverted by the code.
		what = "У тебе немає підписок, але твої дані все одно буде видалено."
	} else {
		what = fmt.Sprintf("Це видалить <b>усі %d підписок</b> і всі твої дані.", total)
	}

	b.reply(ctx, chatID, what+
		"\n\nДію не можна скасувати. Перед видаленням я надішлю список твоїх підписок, "+
		"щоб ти міг відновити їх вручну.\n\n"+
		"Щоб підтвердити, надішли:\n<code>/stop "+stopWord+"</code>", log)
}

// deleteEverything hands back the list and then deletes.
//
// The list goes first, and that order is the point: deletion is irreversible
// and Telegram's terms rule out a soft delete with a grace period (C30), so the
// only way to make a mistake recoverable is to give somebody what they need to
// rebuild it before it is gone. If the send fails, nothing is deleted.
func (b *Bot) deleteEverything(ctx context.Context, chatID int64, log *slog.Logger) {
	items, err := b.allSubscriptions(ctx, chatID)
	if err != nil {
		log.Error("list subscriptions before deletion failed", "err", err)
		b.reply(ctx, chatID, "Не вдалося прочитати твої дані. Нічого не видалено.", log)
		return
	}

	if len(items) > 0 {
		if !b.sendFarewellList(ctx, chatID, items, log) {
			// Deliberately fatal to the deletion. Deleting after failing to
			// hand back the list would remove the one thing that made the
			// action recoverable.
			b.reply(ctx, chatID, "Не вдалося надіслати список підписок. Нічого не видалено — спробуй ще раз.", log)
			return
		}
	}

	existed, err := b.subs.Forget(ctx, chatID)
	if err != nil {
		log.Error("forget user failed", "err", err)
		b.reply(ctx, chatID, "Не вдалося видалити. Спробуй ще раз.", log)
		return
	}

	log.Info("user data deleted", "existed", existed, "subscriptions", len(items))
	b.reply(ctx, chatID,
		"Усі твої дані видалені.\n\nЯкщо захочеш повернутись — просто напиши /start.", log)
}

// allSubscriptions reads the whole list, a batch at a time.
func (b *Bot) allSubscriptions(ctx context.Context, chatID int64) ([]storage.Subscription, error) {
	var all []storage.Subscription
	for {
		items, total, err := b.subs.List(ctx, chatID, farewellBatch, len(all))
		if err != nil {
			return nil, err
		}
		all = append(all, items...)
		if len(items) == 0 || len(all) >= total {
			return all, nil
		}
	}
}

// sendFarewellList sends every subscription as plain text, reporting whether
// all of it arrived.
func (b *Bot) sendFarewellList(ctx context.Context, chatID int64,
	items []storage.Subscription, log *slog.Logger,
) bool {
	for i, text := range farewellMessages(items) {
		if i > 0 {
			// Telegram's one message a second per chat (SPEC C3). A 429 here
			// would refuse the deletion over our own haste.
			if err := sleepCtx(ctx, time.Second); err != nil {
				return false
			}
		}
		if err := b.client.SendHTML(ctx, chatID, text); err != nil {
			log.Error("could not send the farewell list", "part", i+1, "err", err)
			return false
		}
	}
	return true
}

// farewellMessages renders the subscriptions handed back before deletion,
// split so that each part fits in a message.
//
// Separate from the send so it can be tested. Once Forget runs this text is the
// only copy of the data, and getting it wrong is not something a later message
// can fix. It used to be one message of at most 200 names: a long enough list
// was rejected by Telegram, which made deletion impossible, and a longer one
// was cut short.
func farewellMessages(items []storage.Subscription) []string {
	var (
		out  []string
		part strings.Builder
		size int
	)
	write := func(s string) {
		part.WriteString(s)
		size += telegramLen(s)
	}

	write(fmt.Sprintf("Твої підписки перед видаленням — %d:\n\n", len(items)))
	for i, item := range items {
		line := fmt.Sprintf("%d. %s\n", i+1,
			html.EscapeString(trimRunes(item.Name, maxFarewellName)))
		if size+telegramLen(line) > maxMessageLen {
			out = append(out, part.String())
			part.Reset()
			size = 0
		}
		write(line)
	}
	return append(out, part.String())
}

// telegramLen is a length in UTF-16 code units, which is how Telegram counts.
func telegramLen(s string) int { return len(utf16.Encode([]rune(s))) }

// handleStopConfirm answers the buttons an older version of /stop drew.
//
// Kept so a stale message in somebody's history does something sensible rather
// than nothing. It no longer deletes: there is one deletion path now, and it
// needs the word.
func (b *Bot) handleStopConfirm(ctx context.Context, cq *telego.CallbackQuery, answer string, log *slog.Logger) {
	msg := callbackMessage(cq)

	if answer != "yes" {
		b.answerCallback(ctx, cq.ID, "Скасовано", log)
		if msg != nil {
			b.editText(ctx, msg, "Скасовано. Нічого не видалено.", log)
		}
		return
	}

	b.answerCallback(ctx, cq.ID, "Тепер потрібне підтвердження текстом", log)
	if msg != nil {
		b.editText(ctx, msg,
			"Ця кнопка більше не діє.\n\nЩоб видалити всі дані, надішли:\n<code>/stop "+stopWord+"</code>", log)
	}
}

// candidatesFor resolves the cached candidate list behind a card's buttons.
func (b *Bot) candidatesFor(ctx context.Context, cq *telego.CallbackQuery, hash string, log *slog.Logger) ([]musicbrainz.Artist, string, bool) {
	cached, found, err := b.cache.GetByHash(ctx, hash)
	if err != nil {
		log.Warn("search cache lookup by hash failed", "hash", hash, "err", err)
	}
	if !found {
		b.answerCallback(ctx, cq.ID, "Ці результати вже застаріли — пошукай ще раз.", log)
		return nil, "", false
	}
	candidates, err := decodeCandidates(cached.Payload)
	if err != nil {
		b.answerCallback(ctx, cq.ID, "Не можу прочитати ці результати — пошукай ще раз.", log)
		return nil, "", false
	}
	return candidates, cached.Query, true
}

// refreshCard redraws a search card so the button reflects the new state.
func (b *Bot) refreshCard(ctx context.Context, cq *telego.CallbackQuery, query string,
	candidates []musicbrainz.Artist, index int, hash string, subscribed bool, log *slog.Logger,
) {
	msg := callbackMessage(cq)
	if msg == nil {
		return
	}
	text, markup := renderCandidate(query, candidates, index, hash, subscribed, b.now())
	if _, err := b.client.api.EditMessageText(ctx, &telego.EditMessageTextParams{
		ChatID:             telego.ChatID{ID: msg.Chat.ID},
		MessageID:          msg.MessageID,
		Text:               text,
		ParseMode:          telego.ModeHTML,
		ReplyMarkup:        markup,
		LinkPreviewOptions: &telego.LinkPreviewOptions{IsDisabled: true},
	}); err != nil && !isNotModified(err) {
		log.Warn("refresh card failed", "err", err)
	}
}

func (b *Bot) editText(ctx context.Context, msg *telego.Message, text string, log *slog.Logger) {
	if _, err := b.client.api.EditMessageText(ctx, &telego.EditMessageTextParams{
		ChatID:    telego.ChatID{ID: msg.Chat.ID},
		MessageID: msg.MessageID,
		Text:      text,
		ParseMode: telego.ModeHTML,
	}); err != nil && !isNotModified(err) {
		log.Warn("edit message failed", "err", err)
	}
}

// callbackMessage unwraps the message a button belongs to. It is absent for
// very old messages, which Telegram no longer lets us edit.
func callbackMessage(cq *telego.CallbackQuery) *telego.Message {
	if cq.Message == nil {
		return nil
	}
	return cq.Message.Message()
}

// isNotModified matches the error Telegram returns when an edit would change
// nothing — a double tap on the same button. Not worth logging.
func isNotModified(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "not modified")
}

func (b *Bot) handleSendError(ctx context.Context, chatID int64, err error, log *slog.Logger) {
	if IsUserGone(err) {
		if serr := b.users.SetBlocked(ctx, chatID, true); serr != nil {
			log.Error("record block status", "err", serr)
		}
		return
	}
	log.Warn("send failed", "err", err)
}
