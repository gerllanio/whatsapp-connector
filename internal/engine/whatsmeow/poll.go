package whatsmeow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"

	wm "go.mau.fi/whatsmeow"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	waEvents "go.mau.fi/whatsmeow/types/events"

	"github.com/fazer-ai/whatsapp-connector/internal/protocol"
)

// A poll, and the votes on it.
//
// The poll is a message like any other and renders as one. A vote is not: it is sealed
// under the secret the poll carried, names the poll by its key, and replaces whatever the
// voter selected before, so it travels as an event of its own rather than as a bubble.
// The secret is whatsmeow's to keep, and it keeps it on every road a poll reaches this
// device by: received, sent from here, sent from the phone, or out of a history dump.

// pollBody renders a poll, in any of the three arms WhatsApp has sent one in.
//
// The later arms are the same message under another field number, which is how WhatsApp
// keeps an older client from rendering a shape it does not know. The arms after these
// three are left to the placeholder: nothing here has seen what they carry.
//
// A poll outside the contract's bounds is the placeholder too, rather than a poll the
// client would refuse: a frame a strict client rejects whole takes the message down with
// it, and the placeholder at least says somebody sent something.
func pollBody(event *waEvents.Message) (body, bool) {
	message := event.Message
	asked := message.GetPollCreationMessage()
	if asked == nil {
		asked = message.GetPollCreationMessageV2()
	}
	if asked == nil {
		asked = message.GetPollCreationMessageV3()
	}
	if asked == nil {
		return body{}, false
	}
	options := make([]string, 0, len(asked.GetOptions()))
	for _, option := range asked.GetOptions() {
		options = append(options, option.GetOptionName())
	}
	poll := protocol.Poll(asked.GetName(), options, int(asked.GetSelectableOptionsCount()))
	if poll.Check() != nil {
		return body{}, false
	}
	return body{content: poll, context: asked.GetContextInfo()}, true
}

// pollVoteOf opens a vote and renders `message.poll_vote`, or says why it could not.
//
// The failures split the way a sealed reaction's do, for the same reasons. A socket that
// is not up yet, or a store that ran out of time, is not final, and the stanza is kept
// for a redelivery that can open it. A secret this session never had is final: the poll
// was created before this device was linked and never reached it, and a redelivery brings
// the same ciphertext and no key, so the vote is acknowledged and lost, with a line in
// the log, rather than kept for as long as the session is up.
func (s *Session) pollVoteOf(event *waEvents.Message, update *waE2E.PollUpdateMessage) change {
	poll := update.GetPollCreationMessageKey().GetID()
	switch {
	case poll == "":
		return dropping("dropping a poll vote that names no poll")
	case event.Info.ID == "":
		// The client deduplicates on it. Nothing arrives later that supplies one.
		return dropping("dropping a poll vote with no id of its own")
	}
	chat, voter, addressed := s.whereAndWho(event)
	if !addressed {
		return dropping("dropping a poll vote this build cannot address")
	}

	open := s.unsealVote
	if open == nil {
		open = s.unsealVoteOverStore
	}
	// Bounded, because this runs on whatsmeow's own node handler: a store that never
	// answers would hold the socket's next node behind it with nothing to release it.
	ctx, cancel := context.WithTimeout(s.ctx, s.storeLimit)
	defer cancel()

	vote, err := open(ctx, event)
	switch {
	case errors.Is(err, wm.ErrNotLoggedIn), errors.Is(err, wm.ErrClientIsNil),
		errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return withholding("withholding an acknowledgement for a poll vote this session could not reach its keys for").because(err)
	case err != nil:
		return dropping("dropping a poll vote this session has no key for").because(err)
	}

	hashes := make([]string, 0, len(vote.GetSelectedOptions()))
	for _, selected := range vote.GetSelectedOptions() {
		if len(selected) != sha256.Size {
			// What the voter's client wrote, authenticated but not checked by anybody:
			// published, it is a hash no option has, and a frame a strict client refuses.
			return dropping("dropping a poll vote that selects something other than an option's hash")
		}
		hashes = append(hashes, hex.EncodeToString(selected))
	}
	return publishing(protocol.EventMessagePollVote, protocol.MessagePollVote{
		Chat:                 chat,
		Voter:                voter,
		FromMe:               event.Info.IsFromMe,
		PollID:               poll,
		VoteID:               event.Info.ID,
		Timestamp:            stampedAt(update.GetSenderTimestampMS(), event),
		SelectedOptionHashes: hashes,
	})
}

// unsealVoteOverStore is what opens a vote when nothing has replaced it: the socket's own
// device store, where the poll's secret was put as the poll arrived or went out.
func (s *Session) unsealVoteOverStore(ctx context.Context, event *waEvents.Message) (*waE2E.PollVoteMessage, error) {
	return s.current().DecryptPollVote(ctx, event)
}
