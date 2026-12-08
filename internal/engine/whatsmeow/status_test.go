package whatsmeow

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	wm "go.mau.fi/whatsmeow"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	waTypes "go.mau.fi/whatsmeow/types"

	"github.com/fazer-ai/whatsapp-connector/internal/protocol"
)

// audience stands in for whatsmeow's list of who a status goes to, which needs a socket
// and the device's contacts.
type audience struct {
	list  []waTypes.JID
	err   error
	asked int
}

func (a *audience) hand(context.Context, *wm.Client) ([]waTypes.JID, error) {
	a.asked++
	return a.list, a.err
}

// statusSession is a connected session posting through doubles for everything that needs
// WhatsApp: the audience, the fetch, the upload and the wire. The audience is two contacts
// and the account itself, which whatsmeow puts on every status's list.
func statusSession(t *testing.T) (*Session, *audience, *serving, *uploads, *wire) {
	t.Helper()

	session, files, sent := outboundSession(t)
	reach := &audience{list: []waTypes.JID{
		waTypes.NewJID("5511999990002", waTypes.DefaultUserServer),
		waTypes.NewJID("5511999990003", waTypes.DefaultUserServer),
		waTypes.NewJID("5511999990001", waTypes.DefaultUserServer),
	}}
	session.statusRecipients = reach.hand
	wired := &wire{}
	session.handOver = wired.hand
	return session, reach, files, sent, wired
}

func postStatusFixture(t *testing.T, name string) *protocol.Command {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "contract", "fixtures", "commands", name))
	if err != nil {
		t.Fatalf("read the fixture: %v", err)
	}
	var command protocol.Command
	if err := json.Unmarshal(raw, &command); err != nil {
		t.Fatalf("parse the fixture: %v", err)
	}
	if command.Type != protocol.CommandStatusPost {
		t.Fatalf("%s is a %s, not a status.post", name, command.Type)
	}
	return &command
}

// Each status the contract posts goes to the status broadcast under the caller's id, in
// the shape WhatsApp's own clients post it, and is answered with that id and how many
// accounts besides this one it was addressed to.
func TestTheStatusesTheContractPostsGoOutToTheStatusBroadcast(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		fixture string
		kind    wm.MediaType
		check   func(t *testing.T, message *waE2E.Message)
	}{
		{"status_post_text.json", "", func(t *testing.T, message *waE2E.Message) {
			text := message.GetExtendedTextMessage()
			if text.GetText() != "Atendimento hoje até as 18h." {
				t.Fatalf("the status says %q", text.GetText())
			}
			if text.GetBackgroundArgb() != 0xFF128C7E || text.GetTextArgb() != statusTextColour {
				t.Fatalf("the card is %#x with words in %#x", text.GetBackgroundArgb(), text.GetTextArgb())
			}
			if text.Font == nil || text.GetFont() != waE2E.ExtendedTextMessage_MORNINGBREEZE_REGULAR {
				t.Fatalf("the font is %v", text.Font)
			}
		}},
		{"status_post_image.json", wm.MediaImage, func(t *testing.T, message *waE2E.Message) {
			if message.GetImageMessage().GetCaption() != "Promoção da semana" {
				t.Fatalf("the image went out as %v", message)
			}
		}},
		{"status_post_video.json", wm.MediaVideo, func(t *testing.T, message *waE2E.Message) {
			if message.GetPtvMessage() != nil || message.GetVideoMessage().GetCaption() != "Bastidores da loja" {
				t.Fatalf("the video went out as %v", message)
			}
		}},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			t.Parallel()

			session, _, files, sent, wired := statusSession(t)
			command := postStatusFixture(t, tc.fixture)
			var body struct {
				MessageID string `json:"message_id"`
				Content   struct {
					Size int `json:"size"`
				} `json:"content"`
			}
			if err := json.Unmarshal(command.Payload, &body); err != nil {
				t.Fatalf("read the payload: %v", err)
			}
			files.answer(make([]byte, body.Content.Size), "")

			reply, err := session.postStatus(t.Context(), command)
			if err != nil {
				t.Fatalf("postStatus: %v", err)
			}
			if wired.to != waTypes.StatusBroadcastJID || wired.id != body.MessageID {
				t.Fatalf("went to %s as %q, want %s as %q", wired.to, wired.id, waTypes.StatusBroadcastJID, body.MessageID)
			}
			tc.check(t, wired.message)
			if tc.kind != "" && sent.kind() != tc.kind {
				t.Fatalf("the file was uploaded as %q, want %q", sent.kind(), tc.kind)
			}
			var result map[string]any
			if err := json.Unmarshal(reply, &result); err != nil {
				t.Fatalf("the reply is not an object: %s", reply)
			}
			want := map[string]any{"message_id": body.MessageID, "recipients": float64(2)}
			if !reflect.DeepEqual(result, want) {
				t.Fatalf("answered %s, want %v", reply, want)
			}
		})
	}
}

// Through the session's own switch, so a command the catalog knows and the engine does not
// route is caught here rather than answered `unsupported` in production.
func TestAStatusPostIsCarriedOutByTheSession(t *testing.T) {
	t.Parallel()

	session, _, _, _, wired := statusSession(t)
	if _, err := session.Execute(t.Context(), postStatusFixture(t, "status_post_text.json")); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if wired.to != waTypes.StatusBroadcastJID {
		t.Fatalf("the status went to %s", wired.to)
	}
}

// A text status with no colour or font named is drawn on WhatsApp's own colour and left
// to the phone's default font, and an explicit null reads as absent.
func TestATextStatusWithNoColourIsDrawnOnTheDefault(t *testing.T) {
	t.Parallel()

	for name, payload := range map[string]string{
		"absent": `{"message_id":"3EB0STATUS","content":{"type":"text","body":"oi"}}`,
		"null":   `{"message_id":"3EB0STATUS","content":{"type":"text","body":"oi"},"background_argb":null,"font":null}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			session, _, _, _, wired := statusSession(t)
			if _, err := session.postStatus(t.Context(), &protocol.Command{
				Type: protocol.CommandStatusPost, Payload: json.RawMessage(payload),
			}); err != nil {
				t.Fatalf("postStatus: %v", err)
			}
			text := wired.message.GetExtendedTextMessage()
			if text.GetBackgroundArgb() != statusBackground || text.Font != nil {
				t.Fatalf("drawn on %#x in font %v", text.GetBackgroundArgb(), text.Font)
			}
		})
	}
}

// Everything a status cannot be is refused before anything is asked of WhatsApp, rather
// than posted as something else.
func TestAStatusThisConnectorCannotPostIsRefused(t *testing.T) {
	t.Parallel()

	const ref = `"ref":{"kind":"url","url":"http://rails:3000/blob"}`
	for _, tc := range []struct{ name, payload string }{
		{"a payload that is not a status at all", `not json`},
		{"a status that names no message", `{"content":{"type":"text","body":"oi"}}`},
		{"a status with no content", `{"message_id":"3EB0"}`},
		{"a text with no body", `{"message_id":"3EB0","content":{"type":"text","body":""}}`},
		{"a location", `{"message_id":"3EB0","content":{"type":"location","latitude":1,"longitude":2}}`},
		{"a poll", `{"message_id":"3EB0","content":{"type":"poll","name":"a","options":["b","c"],"selectable_count":1}}`},
		{"an audio", `{"message_id":"3EB0","content":{"type":"media","kind":"audio",` + ref + `}}`},
		{"a document", `{"message_id":"3EB0","content":{"type":"media","kind":"document",` + ref + `}}`},
		{"a sticker", `{"message_id":"3EB0","content":{"type":"media","kind":"sticker",` + ref + `}}`},
		{"a video note", `{"message_id":"3EB0","content":{"type":"media","kind":"video","video_note":true,` + ref + `}}`},
		{"an image naming no file", `{"message_id":"3EB0","content":{"type":"media","kind":"image"}}`},
		{"a colour on an image", `{"message_id":"3EB0","content":{"type":"media","kind":"image",` + ref + `},"background_argb":4278190080}`},
		{"a font on a video", `{"message_id":"3EB0","content":{"type":"media","kind":"video",` + ref + `},"font":0}`},
		{"a negative colour", `{"message_id":"3EB0","content":{"type":"text","body":"oi"},"background_argb":-1}`},
		{"a colour past 32 bits", `{"message_id":"3EB0","content":{"type":"text","body":"oi"},"background_argb":4294967296}`},
		{"a colour that is not a whole number", `{"message_id":"3EB0","content":{"type":"text","body":"oi"},"background_argb":1.5}`},
		{"a font off WhatsApp's list", `{"message_id":"3EB0","content":{"type":"text","body":"oi"},"font":3}`},
		{"a font past the enum's width", `{"message_id":"3EB0","content":{"type":"text","body":"oi"},"font":4294967303}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			session, reach, files, _, wired := statusSession(t)
			_, err := session.postStatus(t.Context(), &protocol.Command{
				Type: protocol.CommandStatusPost, Payload: json.RawMessage(tc.payload),
			})
			assertCode(t, err, protocol.ErrorInvalidPayload)
			if reach.asked != 0 || files.count() != 0 || wired.message != nil {
				t.Fatalf("a refused status reached WhatsApp: audience asked %d times, %d fetches, wire %v",
					reach.asked, files.count(), wired.message)
			}
		})
	}
}

// A status nobody but the account would see is refused before the file is fetched: it
// would go out, report success, and reach nobody.
func TestAStatusNobodyWouldSeeIsRefusedBeforeTheFile(t *testing.T) {
	t.Parallel()

	for name, list := range map[string][]waTypes.JID{
		"an empty list":           nil,
		"only the account itself": {waTypes.NewJID("5511999990001", waTypes.DefaultUserServer)},
		"only one of its devices": {waTypes.NewADJID("5511999990001", 0, 3)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			session, reach, files, sent, wired := statusSession(t)
			reach.list = list
			_, err := session.postStatus(t.Context(), &protocol.Command{
				Type: protocol.CommandStatusPost, Payload: json.RawMessage(`{"message_id":"3EB0",` +
					`"content":{"type":"media","kind":"image","ref":{"kind":"url","url":"http://rails:3000/blob"}}}`),
			})
			assertCode(t, err, protocol.ErrorRecipientNotOnWhatsapp)
			if files.count() != 0 || sent.count() != 0 || wired.message != nil {
				t.Fatalf("a status nobody would see moved a file or reached the wire")
			}
		})
	}
}

// The count is of accounts, not of devices or of entries: a contact listed once per device
// is one recipient.
func TestTheRecipientsAreCountedOncePerAccount(t *testing.T) {
	t.Parallel()

	session, reach, _, _, _ := statusSession(t)
	reach.list = []waTypes.JID{
		waTypes.NewJID("5511999990002", waTypes.DefaultUserServer),
		waTypes.NewADJID("5511999990002", 0, 4),
		waTypes.NewJID("100000000000009", waTypes.HiddenUserServer),
	}
	reply, err := session.postStatus(t.Context(), &protocol.Command{
		Type: protocol.CommandStatusPost, Payload: json.RawMessage(`{"message_id":"3EB0","content":{"type":"text","body":"oi"}}`),
	})
	if err != nil {
		t.Fatalf("postStatus: %v", err)
	}
	var result struct {
		Recipients int `json:"recipients"`
	}
	if err := json.Unmarshal(reply, &result); err != nil || result.Recipients != 2 {
		t.Fatalf("answered %s, want 2 recipients", reply)
	}
}

// Each way the status privacy request fails keeps its meaning, and none of them posts.
func TestAStatusPrivacyRequestThatFailsSaysWhy(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		err  error
		want protocol.ErrorCode
	}{
		{"WhatsApp refusing it", &wm.IQError{Code: 500}, protocol.ErrorWaError},
		{"WhatsApp rate limiting it", &wm.IQError{Code: 429}, protocol.ErrorRateLimited},
		{"no answer in time", wm.ErrIQTimedOut, protocol.ErrorTimeout},
		{"the connection going during it", wm.ErrIQDisconnected, protocol.ErrorNotConnected},
		{"the contact store failing", errors.New("failed to get contact list from db: disk"), protocol.ErrorInternal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			session, reach, _, _, wired := statusSession(t)
			reach.err = tc.err
			_, err := session.postStatus(t.Context(), &protocol.Command{
				Type: protocol.CommandStatusPost, Payload: json.RawMessage(`{"message_id":"3EB0","content":{"type":"text","body":"oi"}}`),
			})
			assertCode(t, err, tc.want)
			if wired.message != nil {
				t.Fatalf("a status whose audience is unknown was posted: %v", wired.message)
			}
		})
	}
}

// The session's own state, the upload and the post itself answer the way a send does.
func TestAStatusFailsTheWayASendFails(t *testing.T) {
	t.Parallel()

	const text = `{"message_id":"3EB0","content":{"type":"text","body":"oi"}}`
	const image = `{"message_id":"3EB0","content":{"type":"media","kind":"image","ref":{"kind":"url","url":"http://rails:3000/blob"}}}`

	t.Run("a session that never paired", func(t *testing.T) {
		t.Parallel()
		session, _ := newTestSession(t, "")
		_, err := session.postStatus(t.Context(), &protocol.Command{Type: protocol.CommandStatusPost, Payload: json.RawMessage(text)})
		assertCode(t, err, protocol.ErrorNotPaired)
	})
	t.Run("a paired session whose socket is down", func(t *testing.T) {
		t.Parallel()
		session, _ := newTestSession(t, "5511999990001")
		_, err := session.postStatus(t.Context(), &protocol.Command{Type: protocol.CommandStatusPost, Payload: json.RawMessage(text)})
		assertCode(t, err, protocol.ErrorNotConnected)
	})
	t.Run("an upload WhatsApp would not take", func(t *testing.T) {
		t.Parallel()
		session, _, files, sent, wired := statusSession(t)
		files.answer([]byte("jpeg"), "image/jpeg")
		sent.answer(nil, errors.New("upload refused"))
		_, err := session.postStatus(t.Context(), &protocol.Command{Type: protocol.CommandStatusPost, Payload: json.RawMessage(image)})
		assertCode(t, err, protocol.ErrorWaError)
		if wired.message != nil {
			t.Fatalf("a status whose file did not upload was posted: %v", wired.message)
		}
	})
	t.Run("a post WhatsApp did not answer", func(t *testing.T) {
		t.Parallel()
		session, _, _, _, wired := statusSession(t)
		wired.err = wm.ErrMessageTimedOut
		_, err := session.postStatus(t.Context(), &protocol.Command{Type: protocol.CommandStatusPost, Payload: json.RawMessage(text)})
		assertCode(t, err, protocol.ErrorTimeout)
	})
}

// A client that validates a status against the contract is told what the connector will
// refuse, and the fonts the schema lists are the ones the pinned library knows.
func TestTheSchemaRefusesTheStatusesTheConnectorRefuses(t *testing.T) {
	t.Parallel()

	path := filepath.Join("..", "..", "..", "contract", "schema", "protocol.schema.json")
	schema, err := jsonschema.NewCompiler().Compile(path + "#/definitions/command_status_post")
	if err != nil {
		t.Fatalf("compile command_status_post: %v", err)
	}

	const ref = `"ref":{"kind":"url","url":"https://example.com/file"}`
	contents := map[string]string{
		"a text":       `{"type":"text","body":"oi"}`,
		"a location":   `{"type":"location","latitude":1,"longitude":2}`,
		"a poll":       `{"type":"poll","name":"a","options":["b","c"],"selectable_count":1}`,
		"a video note": `{"type":"media","kind":"video","video_note":true,` + ref + `}`,
	}
	for _, kind := range protocol.AllMediaKinds {
		contents["a "+string(kind)] = `{"type":"media","kind":"` + string(kind) + `",` + ref + `}`
		contents["a captioned "+string(kind)] = `{"type":"media","kind":"` + string(kind) + `","caption":"olha",` + ref + `}`
	}
	extras := map[string]string{
		"nothing else":          ``,
		"a colour":              `,"background_argb":4278190080`,
		"a null colour":         `,"background_argb":null`,
		"a colour past 32 bits": `,"background_argb":4294967296`,
		"a font":                `,"font":7`,
		"a null font":           `,"font":null`,
		"a font off the list":   `,"font":3`,
	}
	for contentName, content := range contents {
		for extraName, extra := range extras {
			t.Run(contentName+" with "+extraName, func(t *testing.T) {
				t.Parallel()

				raw := `{"message_id":"3EB0","content":` + content + extra + `}`
				var decoded any
				if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
					t.Fatalf("unmarshal for the schema: %v", err)
				}
				schemaAccepts := schema.Validate(decoded) == nil

				var req statusRequest
				if err := json.Unmarshal([]byte(raw), &req); err != nil {
					t.Fatalf("unmarshal for the connector: %v", err)
				}
				_, _, refusal := planStatus(&req, 1<<30)
				if schemaAccepts != (refusal == nil) {
					t.Fatalf("%s: the schema accepts it is %v and the connector refuses it with %v",
						raw, schemaAccepts, refusal)
				}
			})
		}
	}

	t.Run("the fonts are WhatsApp's", func(t *testing.T) {
		t.Parallel()

		var document struct {
			Definitions struct {
				Status struct {
					Properties struct {
						Font struct {
							Enum []*int32 `json:"enum"`
						} `json:"font"`
					} `json:"properties"`
				} `json:"command_status_post"`
			} `json:"definitions"`
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read the schema: %v", err)
		}
		if err := json.Unmarshal(raw, &document); err != nil {
			t.Fatalf("parse the schema: %v", err)
		}
		var published []int32
		for _, font := range document.Definitions.Status.Properties.Font.Enum {
			if font != nil {
				published = append(published, *font)
			}
		}
		var known []int32
		for font := range waE2E.ExtendedTextMessage_FontType_name {
			known = append(known, font)
		}
		slices.Sort(published)
		slices.Sort(known)
		if !slices.Equal(published, known) {
			t.Fatalf("the schema lists fonts %v and the pinned library knows %v", published, known)
		}
	})
}
