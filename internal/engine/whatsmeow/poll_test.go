package whatsmeow

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	wm "go.mau.fi/whatsmeow"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	waHistorySync "go.mau.fi/whatsmeow/proto/waHistorySync"
	waTypes "go.mau.fi/whatsmeow/types"
	waEvents "go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/fazer-ai/whatsapp-connector/internal/protocol"
)

// The poll the contract's own fixture sends goes out as WhatsApp's poll, with the secret
// every vote on it is sealed under. Without the secret the poll still renders on the
// customer's phone, and no vote on it can ever be read here.
func TestThePollTheContractSendsGoesOutAsWhatsAppsPoll(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "contract", "fixtures", "commands", "message_send_poll.json"))
	if err != nil {
		t.Fatalf("read the fixture: %v", err)
	}
	var command protocol.Command
	if err := json.Unmarshal(raw, &command); err != nil {
		t.Fatalf("parse the fixture: %v", err)
	}
	var req sendRequest
	if err := json.Unmarshal(command.Payload, &req); err != nil {
		t.Fatalf("the fixture is not a send: %v", err)
	}

	quote := &waE2E.ContextInfo{StanzaID: proto.String("3EB0QUOTED")}
	message, plan, err := planBody(&req, quote, 1<<20)
	if err != nil {
		t.Fatalf("planBody: %v", err)
	}
	if plan != nil {
		t.Fatal("a poll asked for a fetch, and there is no file in one")
	}
	poll := message.GetPollCreationMessage()
	if poll.GetName() != "Você aprova a OS 1234?" {
		t.Fatalf("the poll asks %q", poll.GetName())
	}
	var options []string
	for _, option := range poll.GetOptions() {
		options = append(options, option.GetOptionName())
	}
	if strings.Join(options, "|") != "✅ Aceito|❌ Não aceito" {
		t.Fatalf("the poll offers %q", options)
	}
	if poll.GetSelectableOptionsCount() != 1 {
		t.Fatalf("a vote may select %d options, want 1", poll.GetSelectableOptionsCount())
	}
	if poll.GetContextInfo() != quote {
		t.Fatal("the poll lost the quote it was sent with")
	}
	if secret := message.GetMessageContextInfo().GetMessageSecret(); len(secret) != 32 {
		t.Fatalf("the poll goes out with a %d-byte secret, and its votes are sealed under one of 32", len(secret))
	}
}

// What a send is refused for is the contract's bounds, each one alone, with the code a
// client branches on to tell its own bug from WhatsApp's answer.
func TestAPollOutsideTheContractIsRefused(t *testing.T) {
	t.Parallel()

	twelve := `"1","2","3","4","5","6","7","8","9","10","11","12"`
	for _, tc := range []struct{ name, content string }{
		{"no name", `{"type":"poll","name":"","options":["a","b"],"selectable_count":1}`},
		{"a name past 255 characters", `{"type":"poll","name":"` + strings.Repeat("é", 256) + `","options":["a","b"],"selectable_count":1}`},
		{"one option", `{"type":"poll","name":"q","options":["a"],"selectable_count":1}`},
		{"thirteen options", `{"type":"poll","name":"q","options":[` + twelve + `,"13"],"selectable_count":1}`},
		{"an empty option", `{"type":"poll","name":"q","options":["a",""],"selectable_count":1}`},
		{"an option past 100 characters", `{"type":"poll","name":"q","options":["a","` + strings.Repeat("ã", 101) + `"],"selectable_count":1}`},
		{"the same option twice", `{"type":"poll","name":"q","options":["Sim","Sim"],"selectable_count":1}`},
		{"more selections than options", `{"type":"poll","name":"q","options":["a","b"],"selectable_count":3}`},
		{"a negative selection", `{"type":"poll","name":"q","options":["a","b"],"selectable_count":-1}`},
		{"no selection count", `{"type":"poll","name":"q","options":["a","b"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			req := requestOf(t, `{"message_id":"3EB0","to":{"kind":"phone","id":"5511999990001"},"content":`+tc.content+`}`)
			_, _, err := planBody(req, nil, 1<<20)
			assertCode(t, err, protocol.ErrorInvalidPayload)
		})
	}

	// The edges themselves are in: 255 and 100 characters, twelve options, and zero,
	// which is any number of them.
	req := requestOf(t, `{"message_id":"3EB0","to":{"kind":"phone","id":"5511999990001"},"content":`+
		`{"type":"poll","name":"`+strings.Repeat("é", 255)+`","options":["`+strings.Repeat("ã", 100)+`",`+
		strings.TrimPrefix(twelve, `"1",`)+`],"selectable_count":0}}`)
	if _, _, err := planBody(req, nil, 1<<20); err != nil {
		t.Fatalf("a poll at the bounds was refused: %v", err)
	}
}

// The same poll, in each of the three arms WhatsApp has sent one in, is published as a
// poll the contract carries, quote and all.
func TestAPollIsPublishedAsAPollInEveryArmItArrivesIn(t *testing.T) {
	t.Parallel()

	asked := func() *waE2E.PollCreationMessage {
		return &waE2E.PollCreationMessage{
			Name: proto.String("Qual dia fica melhor?"),
			Options: []*waE2E.PollCreationMessage_Option{
				{OptionName: proto.String("Segunda")},
				{OptionName: proto.String("Terça")},
				{OptionName: proto.String("Quarta")},
			},
			SelectableOptionsCount: proto.Uint32(0),
			ContextInfo:            &waE2E.ContextInfo{StanzaID: proto.String("3EB0QUOTED")},
		}
	}
	for _, tc := range []struct {
		arm  string
		body *waE2E.Message
	}{
		{"pollCreationMessage", &waE2E.Message{PollCreationMessage: asked()}},
		{"pollCreationMessageV2", &waE2E.Message{PollCreationMessageV2: asked()}},
		{"pollCreationMessageV3", &waE2E.Message{
			MessageContextInfo:    &waE2E.MessageContextInfo{MessageSecret: bytes.Repeat([]byte{7}, 32)},
			PollCreationMessageV3: asked(),
		}},
	} {
		t.Run(tc.arm, func(t *testing.T) {
			t.Parallel()

			session, _ := newTestSession(t, "5511999990001")
			event := textMessage("3EB0POLL", "")
			event.Message = tc.body

			emission := publishedBy(t, session, event)
			if emission.Type != protocol.EventMessageReceived {
				t.Fatalf("a poll was published as %s", emission.Type)
			}
			validateAgainstContract(t, "event_message_received", emission.Payload)
			var payload struct {
				Message protocol.InboundMessage `json:"message"`
			}
			if err := json.Unmarshal(emission.Payload, &payload); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			validateInboundAgainstContract(t, &payload.Message)
			if payload.Message.QuotedID != "3EB0QUOTED" {
				t.Errorf("the poll lost the message it answers: %q", payload.Message.QuotedID)
			}

			content := inboundContentOf(t, emission)
			if content["type"] != "poll" || content["name"] != "Qual dia fica melhor?" {
				t.Fatalf("the poll went out as %v", content)
			}
			if options, _ := json.Marshal(content["options"]); string(options) != `["Segunda","Terça","Quarta"]` {
				t.Errorf("the poll offers %s", options)
			}
			if content["selectable_count"] != float64(0) {
				t.Errorf("selectable_count is %v, want 0 (any number), and present", content["selectable_count"])
			}
		})
	}
}

// A poll no WhatsApp client could have written stays the placeholder it was, rather than
// going out as a frame a strict client refuses whole and loses the message with.
func TestAPollOutsideTheContractIsStillThePlaceholder(t *testing.T) {
	t.Parallel()

	option := func(name string) *waE2E.PollCreationMessage_Option {
		return &waE2E.PollCreationMessage_Option{OptionName: proto.String(name)}
	}
	for _, tc := range []struct {
		name string
		poll *waE2E.PollCreationMessage
	}{
		{"one option", &waE2E.PollCreationMessage{Name: proto.String("q"), Options: []*waE2E.PollCreationMessage_Option{option("a")}}},
		{"no name", &waE2E.PollCreationMessage{Options: []*waE2E.PollCreationMessage_Option{option("a"), option("b")}}},
		{"an option twice", &waE2E.PollCreationMessage{Name: proto.String("q"), Options: []*waE2E.PollCreationMessage_Option{option("a"), option("a")}}},
		{"more selections than options", &waE2E.PollCreationMessage{
			Name: proto.String("q"), Options: []*waE2E.PollCreationMessage_Option{option("a"), option("b")},
			SelectableOptionsCount: proto.Uint32(3),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			session, _ := newTestSession(t, "5511999990001")
			event := textMessage("3EB0POLL", "")
			event.Message = &waE2E.Message{PollCreationMessage: tc.poll}

			content := inboundContentOf(t, publishedBy(t, session, event))
			if content["type"] != "unsupported" || content["reason"] != "unknown_type" || content["detail"] != "pollCreationMessage" {
				t.Fatalf("the poll went out as %v", content)
			}
		})
	}
}

// A poll out of a history dump is the same poll, rendered by the same function.
func TestAPollInADumpIsPublishedAsAPoll(t *testing.T) {
	t.Parallel()

	const chat = "5511999990002@s.whatsapp.net"
	session, _ := newTestSession(t, "5511999990001")
	session.setHistory(true)
	poll := pastMessage(chat, "3EB0PP", 1754000001, true, &waE2E.Message{PollCreationMessageV3: &waE2E.PollCreationMessage{
		Name: proto.String("Você aprova a OS 1234?"),
		Options: []*waE2E.PollCreationMessage_Option{
			{OptionName: proto.String("✅ Aceito")}, {OptionName: proto.String("❌ Não aceito")},
		},
		SelectableOptionsCount: proto.Uint32(1),
	}})
	(&historyBench{dump: dumpOf(waHistorySync.HistorySync_RECENT,
		&waHistorySync.Conversation{ID: proto.String(chat), Messages: []*waHistorySync.HistorySyncMsg{poll}})}).install(session)

	acknowledged := make(chan bool, 1)
	go func() {
		acknowledged <- session.receive(historyNotification("NOTIFPOLL", waE2E.HistorySyncType_RECENT))
	}()
	slices, _ := slicesUntil(t, session, acknowledged)
	if len(slices) != 1 || len(slices[0].Messages) != 1 {
		t.Fatalf("published %+v, want the poll", slices)
	}
	content, ok := slices[0].Messages[0].Content.(map[string]any)
	if !ok || content["type"] != "poll" || content["selectable_count"] != float64(1) {
		t.Fatalf("the poll in the dump went out as %v", slices[0].Messages[0].Content)
	}
}

func optionHash(option string) []byte {
	sum := sha256.Sum256([]byte(option))
	return sum[:]
}

func optionHex(option string) string { return hex.EncodeToString(optionHash(option)) }

// voteEvent is a vote stanza from the customer of the direct chat textMessage builds.
// What it carries sealed is whatever the stand-in for the decryption answers.
func voteEvent(stanzaID, pollID string, at int64) *waEvents.Message {
	event := textMessage(stanzaID, "")
	event.Message = &waE2E.Message{PollUpdateMessage: &waE2E.PollUpdateMessage{
		PollCreationMessageKey: messageKey(pollID),
		Vote:                   &waE2E.PollEncValue{EncPayload: []byte("cifrado"), EncIV: make([]byte, 12)},
		SenderTimestampMS:      proto.Int64(at),
	}}
	return event
}

func openingAs(selected ...[]byte) func(context.Context, *waEvents.Message) (*waE2E.PollVoteMessage, error) {
	return func(context.Context, *waEvents.Message) (*waE2E.PollVoteMessage, error) {
		return &waE2E.PollVoteMessage{SelectedOptions: selected}, nil
	}
}

// A vote is its own event, naming the poll and the vote apart, with the options as the
// hashes the client maps back to the poll it holds -- and never also a message.
func TestAVoteIsPublishedAsItsOwnEvent(t *testing.T) {
	t.Parallel()

	session, _ := newTestSession(t, "5511999990001")
	session.unsealVote = openingAs(optionHash("✅ Aceito"))

	emission := publishedBy(t, session, voteEvent(carrier, subject, 1755000009000))
	if emission.Type != protocol.EventMessagePollVote {
		t.Fatalf("a vote was published as %s, want %s", emission.Type, protocol.EventMessagePollVote)
	}
	validateAgainstContract(t, "event_message_poll_vote", emission.Payload)

	var vote protocol.MessagePollVote
	if err := json.Unmarshal(emission.Payload, &vote); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if vote.PollID != subject || vote.VoteID != carrier {
		t.Errorf("the vote is %q on %q, want %q on %q", vote.VoteID, vote.PollID, carrier, subject)
	}
	if vote.FromMe || vote.Voter == nil || vote.Voter.Phone != "5511999990001" {
		t.Errorf("the customer's vote was attributed to %+v (from_me %v)", vote.Voter, vote.FromMe)
	}
	if vote.Chat != (protocol.Address{Kind: protocol.AddressPhone, ID: "5511999990001"}) {
		t.Errorf("the vote is in %+v", vote.Chat)
	}
	if len(vote.SelectedOptionHashes) != 1 || vote.SelectedOptionHashes[0] != optionHex("✅ Aceito") {
		t.Errorf("the vote selects %q, want the hash of ✅ Aceito", vote.SelectedOptionHashes)
	}
	// The voter's own clock: two votes of one person are one row and the later one wins.
	if vote.Timestamp != 1755000009000 {
		t.Errorf("the vote is stamped %d, want the voter's own clock", vote.Timestamp)
	}

	select {
	case extra := <-session.Events():
		t.Fatalf("the vote was also published as %s", extra.Type)
	case <-time.After(50 * time.Millisecond):
	}
}

// A vote taken back is a vote selecting nothing, and the list says so rather than being
// left out, which would read as a vote that said nothing.
func TestAVoteTakenBackSelectsNothingAndSaysSo(t *testing.T) {
	t.Parallel()

	session, _ := newTestSession(t, "5511999990001")
	session.unsealVote = openingAs()

	emission := publishedBy(t, session, voteEvent(carrier, subject, 1755000009000))
	validateAgainstContract(t, "event_message_poll_vote", emission.Payload)
	if !strings.Contains(string(emission.Payload), `"selected_option_hashes":[]`) {
		t.Fatalf("a vote taken back went out as %s", emission.Payload)
	}
}

// The account's own vote, cast on the phone, is the account's: from_me, and no voter,
// which is how every other echo names its sender.
func TestTheAccountsOwnVoteIsFromMe(t *testing.T) {
	t.Parallel()

	session, _ := newTestSession(t, "5511999990001")
	session.unsealVote = openingAs(optionHash("Segunda"), optionHash("Quarta"))
	event := voteEvent(carrier, subject, 1755000009000)
	event.Info.IsFromMe = true

	emission := publishedBy(t, session, event)
	validateAgainstContract(t, "event_message_poll_vote", emission.Payload)
	payload := decode(t, emission.Payload)
	if payload["from_me"] != true {
		t.Fatal("the account's own vote was published as somebody else's")
	}
	if _, named := payload["voter"]; named {
		t.Fatalf("the account's own vote names a voter: %v", payload["voter"])
	}
	if hashes, _ := json.Marshal(payload["selected_option_hashes"]); string(hashes) !=
		`["`+optionHex("Segunda")+`","`+optionHex("Quarta")+`"]` {
		t.Fatalf("the vote selects %s", hashes)
	}
}

// Opening a vote fails two ways, and they are opposite answers, as a sealed reaction's
// are: a session that could open it on a redelivery keeps it, and one that never had the
// poll's secret acknowledges it, publishing nothing, rather than having it sent again for
// as long as the session is up.
func TestAVoteThatWillNotOpenKeepsOnlyWhatARedeliveryCouldFix(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		err     error
		keeping bool
	}{
		{"a socket that is not up yet", wm.ErrNotLoggedIn, true},
		{"a client that is gone", wm.ErrClientIsNil, true},
		{"a store that ran out of time", context.DeadlineExceeded, true},
		{"a session on its way out", context.Canceled, true},
		{"a poll this session never saw", wm.ErrOriginalMessageSecretNotFound, false},
		{"a payload that will not open", errors.New("failed to decrypt poll vote: cipher: message authentication failed"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			session, _ := newTestSession(t, "5511999990001")
			session.deliverWait = 50 * time.Millisecond
			session.unsealVote = func(context.Context, *waEvents.Message) (*waE2E.PollVoteMessage, error) {
				return nil, tc.err
			}

			acknowledged := publishedNothing(t, session, voteEvent(carrier, subject, 1755000009000))
			if tc.keeping && acknowledged {
				t.Fatal("a vote a ready session could have opened was acknowledged, so WhatsApp will not send it again")
			}
			if !tc.keeping && !acknowledged {
				t.Fatal("a vote nothing can ever open was kept, and WhatsApp will send it again for as long as this session is up")
			}
		})
	}
}

// Without a stand-in, against a store that never filed the poll's secret: the vote is
// acknowledged and nothing is published, neither the event nor a placeholder.
func TestAVoteOnAPollThisDeviceNeverSawIsAcknowledgedAndNotPublished(t *testing.T) {
	t.Parallel()

	session, _ := newTestSession(t, "5511999990001")
	session.deliverWait = 50 * time.Millisecond
	if !publishedNothing(t, session, voteEvent(carrier, subject, 1755000009000)) {
		t.Fatal("a vote on a poll this device never saw was kept for a redelivery that brings no key")
	}
}

// What cannot be a vote on anything is dropped and acknowledged: no poll to put it on, no
// id of its own to deduplicate it by, or a selection that is not an option's hash.
func TestAVoteThatNamesNothingIsDroppedAndAcknowledged(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		change func(*waEvents.Message)
		open   func(context.Context, *waEvents.Message) (*waE2E.PollVoteMessage, error)
	}{
		{"no poll", func(event *waEvents.Message) {
			event.Message.PollUpdateMessage.PollCreationMessageKey = nil
		}, openingAs(optionHash("a"))},
		{"no id of its own", func(event *waEvents.Message) { event.Info.ID = "" }, openingAs(optionHash("a"))},
		{"a selection that is not a hash", func(*waEvents.Message) {}, openingAs([]byte("a"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			session, _ := newTestSession(t, "5511999990001")
			session.deliverWait = 50 * time.Millisecond
			session.unsealVote = tc.open
			event := voteEvent(carrier, subject, 1755000009000)
			tc.change(event)
			if !publishedNothing(t, session, event) {
				t.Fatal("a vote on nothing was kept, and it names nothing on the way back either")
			}
		})
	}
}

// The wiring, against whatsmeow's own crypto rather than a stand-in, in the shape the
// business case has: this account sent the poll, so its secret was filed under the
// account's own id, and the customer's phone sealed the vote under its own.
func TestACustomersVoteOpensAgainstWhatsmeowsOwnCrypto(t *testing.T) {
	t.Parallel()

	session, _ := newTestSession(t, "5511999990001")
	customer, _ := newTestSession(t, "5511988887777")
	us := waTypes.NewJID("5511999990001", waTypes.DefaultUserServer)
	them := waTypes.NewJID("5511988887777", waTypes.DefaultUserServer)
	secret := bytes.Repeat([]byte{7}, 32)

	// What SendMessage files for the poll on this side, and what the customer's device
	// files when the poll arrives there.
	if err := session.current().Store.MsgSecrets.PutMessageSecret(t.Context(), them, us, subject, secret); err != nil {
		t.Fatalf("PutMessageSecret: %v", err)
	}
	if err := customer.current().Store.MsgSecrets.PutMessageSecret(t.Context(), us, us, subject, secret); err != nil {
		t.Fatalf("PutMessageSecret: %v", err)
	}
	sealed, err := customer.current().EncryptPollVote(t.Context(), &waTypes.MessageInfo{
		ID:            subject,
		MessageSource: waTypes.MessageSource{Chat: us, Sender: us},
	}, &waE2E.PollVoteMessage{SelectedOptions: wm.HashPollOptions([]string{"❌ Não aceito"})})
	if err != nil {
		t.Fatalf("EncryptPollVote: %v", err)
	}

	event := textMessage(carrier, "")
	event.Info.Chat, event.Info.Sender = them, them
	event.Message = &waE2E.Message{PollUpdateMessage: sealed}

	emission := publishedBy(t, session, event)
	if emission.Type != protocol.EventMessagePollVote {
		t.Fatalf("what came out is %s", emission.Type)
	}
	var vote protocol.MessagePollVote
	if err := json.Unmarshal(emission.Payload, &vote); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if vote.PollID != subject || len(vote.SelectedOptionHashes) != 1 || vote.SelectedOptionHashes[0] != optionHex("❌ Não aceito") {
		t.Fatalf("the vote is %+v, and what was sealed was ❌ Não aceito on %q", vote, subject)
	}
}
