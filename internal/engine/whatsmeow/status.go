package whatsmeow

import (
	"context"
	"encoding/json"
	"fmt"
	"math"

	wm "go.mau.fi/whatsmeow"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	waTypes "go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"

	"github.com/fazer-ai/whatsapp-connector/internal/protocol"
)

// statusRequest is `status.post`, decoded: a `message.send` with no chat, because a status
// always goes to the account's own status broadcast, and with the two things only a text
// status has.
//
// The id is the caller's for the reason a send's is: a redelivery goes out under the same
// one and the phones that already have the status discard the repeat.
//
// The colour and the font are pointers because zero is a value of each -- a transparent
// black and WhatsApp's system font -- and a caller that named neither gets the defaults
// rather than either of those.
type statusRequest struct {
	MessageID      string          `json:"message_id"`
	Content        json.RawMessage `json:"content"`
	BackgroundARGB *int64          `json:"background_argb"`
	Font           *int64          `json:"font"`
}

// statusBackground is the colour a text status is drawn on when the caller names none:
// WhatsApp's own dark teal, opaque. A text status always carries one, because a phone
// draws one that carries none on whatever it defaults to, which is not the same colour on
// every client.
const statusBackground uint32 = 0xFF075E54

// statusTextColour is the colour of the words on a text status, opaque white, which is
// what WhatsApp's own clients write on every background they offer. The contract has no
// field for it: a status written in a colour the background hides is not one a phone lets
// anybody write.
const statusTextColour uint32 = 0xFFFFFFFF

// postStatus carries out `status.post` and answers the id of the status and how many
// accounts it was addressed to.
//
// The order is a send's: everything the payload alone can be refused for first, then the
// session's own state, then the work that needs WhatsApp. The audience comes before the
// file, because a status nobody would see is refused without fetching or uploading
// anything.
func (s *Session) postStatus(ctx context.Context, command *protocol.Command) (json.RawMessage, error) {
	var req statusRequest
	if err := json.Unmarshal(command.Payload, &req); err != nil {
		return nil, protocol.NewError(protocol.ErrorInvalidPayload, "a status has to say what to post")
	}
	if req.MessageID == "" {
		return nil, protocol.NewError(protocol.ErrorInvalidPayload, "a status has to name the message it is posting")
	}
	message, plan, err := planStatus(&req, s.sendLimit)
	if err != nil {
		return nil, err
	}

	if err := s.readyToSend(); err != nil {
		return nil, err
	}
	recipients, err := s.statusAudience(ctx)
	if err != nil {
		return nil, err
	}

	if plan != nil {
		building, cancel := context.WithTimeout(ctx, s.uploadWait)
		defer cancel()
		if message, err = s.mediaToSend(building, plan, nil); err != nil {
			return nil, err
		}
	}

	sent, err := s.putOnTheWire(ctx, waTypes.StatusBroadcastJID, req.MessageID, message)
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{
		"message_id": sent.ID,
		"recipients": recipients,
	})
}

// planStatus works out what the caller asked to post, without touching the network, the
// way planBody does for a send. It answers a built message for a text and a plan for a
// file.
//
// What a status can be is narrower than what a message can: a text, an image or a video,
// which is what WhatsApp's own clients post. Everything else is refused rather than
// posted as something WhatsApp might show differently from what the caller wrote, and so
// are the colour and the font on a file, which WhatsApp shows as it is.
func planStatus(req *statusRequest, limit int64) (*waE2E.Message, *mediaPlan, error) {
	var body bodyType
	if err := json.Unmarshal(req.Content, &body); err != nil {
		return nil, nil, protocol.NewError(protocol.ErrorInvalidPayload,
			"a status has to say what kind of body it is posting")
	}

	switch body.Type {
	case "text":
		content, err := decodeBody[textContent](req.Content, body.Type)
		if err != nil {
			return nil, nil, err
		}
		message, err := statusText(&content, req.BackgroundARGB, req.Font)
		return message, nil, err
	case "media":
		if req.BackgroundARGB != nil || req.Font != nil {
			return nil, nil, protocol.NewError(protocol.ErrorInvalidPayload,
				"a background colour and a font belong to a text status: an image or a video is shown as it is")
		}
		content, err := decodeBody[mediaContent](req.Content, body.Type)
		if err != nil {
			return nil, nil, err
		}
		if content.Kind != protocol.MediaImage && content.Kind != protocol.MediaVideo {
			return nil, nil, protocol.NewError(protocol.ErrorInvalidPayload,
				fmt.Sprintf("a status is text, an image or a video, and this is %q", content.Kind))
		}
		if content.VideoNote {
			return nil, nil, protocol.NewError(protocol.ErrorInvalidPayload,
				"a status is not played in a circle: post the video without video_note")
		}
		plan, err := planMedia(&content, limit)
		return nil, plan, err
	default:
		return nil, nil, protocol.NewError(protocol.ErrorInvalidPayload,
			fmt.Sprintf("a status is text, an image or a video, not %q", body.Type))
	}
}

// statusText renders a text status the way WhatsApp's own clients do: the words on a
// coloured card, in the font the caller picked, as an ExtendedTextMessage. A plain
// conversation body would post the words with no card, which a phone shows as a bare line
// of text rather than as the status somebody wrote.
func statusText(content *textContent, background, font *int64) (*waE2E.Message, error) {
	if content.Body == "" {
		return nil, protocol.NewError(protocol.ErrorInvalidPayload, "a text status with no body is not a status")
	}
	colour := statusBackground
	if background != nil {
		if *background < 0 || *background > math.MaxUint32 {
			return nil, protocol.NewError(protocol.ErrorInvalidPayload,
				fmt.Sprintf("%d is not a colour: background_argb is 0xAARRGGBB, from 0 to %d", *background, uint32(math.MaxUint32)))
		}
		colour = uint32(*background)
	}
	text := &waE2E.ExtendedTextMessage{
		Text:           proto.String(content.Body),
		TextArgb:       proto.Uint32(statusTextColour),
		BackgroundArgb: proto.Uint32(colour),
	}
	if font != nil {
		// WhatsApp's own list, read from the pinned library rather than copied: a font a
		// phone does not have is drawn in whatever it falls back to, which is not what the
		// caller picked, and the post would report success.
		if *font < math.MinInt32 || *font > math.MaxInt32 {
			return nil, protocol.NewError(protocol.ErrorInvalidPayload,
				fmt.Sprintf("%d is not one of WhatsApp's status fonts", *font))
		}
		if _, known := waE2E.ExtendedTextMessage_FontType_name[int32(*font)]; !known {
			return nil, protocol.NewError(protocol.ErrorInvalidPayload,
				fmt.Sprintf("%d is not one of WhatsApp's status fonts", *font))
		}
		text.Font = waE2E.ExtendedTextMessage_FontType(*font).Enum()
	}
	return &waE2E.Message{ExtendedTextMessage: text}, nil
}

// statusAudience counts the accounts a status posted now would be addressed to, and
// refuses a status nobody would see.
//
// It asks the very function whatsmeow's own send asks, a moment before the send asks it
// again: the account's status privacy from WhatsApp, and, unless that is a list of
// chosen contacts, the contacts in this device's store minus the ones excluded. So the
// number is the one the send is about to use, give or take a contact saved in between,
// and it costs one more round trip to WhatsApp per status. The account's own other devices
// are not counted: whatsmeow adds the account to every status, and a status with nobody
// else on the list is one only the poster sees. That is refused, because the post would go
// out, report success, and reach nobody -- which is what a device whose contacts have not
// been synced yet would do on every status it posted.
func (s *Session) statusAudience(ctx context.Context) (int, error) {
	audience := s.statusRecipients
	if audience == nil {
		audience = statusRecipientsOverClient
	}
	recipients, err := audience(ctx, s.current())
	if err != nil {
		return 0, contactFailure(err, "status privacy request")
	}
	phone, lid := s.identity()
	counted := make(map[waTypes.JID]bool, len(recipients))
	for _, recipient := range recipients {
		recipient = recipient.ToNonAD()
		if recipient.User == phone || recipient.User == lid {
			continue
		}
		counted[recipient] = true
	}
	if len(counted) == 0 {
		return 0, protocol.NewError(protocol.ErrorRecipientNotOnWhatsapp,
			"nobody would see this status: the account's status privacy reaches none of its contacts")
	}
	return len(counted), nil
}

// statusRecipientsOverClient is whatsmeow's own list of who a status goes to.
//
// Through DangerousInternals because it is the only way to it: SendMessage resolves the
// list and keeps it, and copying the rule here would be a second reading of the privacy
// setting that drifts the first time the library changes its own.
func statusRecipientsOverClient(ctx context.Context, client *wm.Client) ([]waTypes.JID, error) {
	//nolint:staticcheck,wrapcheck // the only route to the list the send uses; classified by the caller
	return client.DangerousInternals().GetStatusBroadcastRecipients(ctx)
}
