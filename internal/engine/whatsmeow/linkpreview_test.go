package whatsmeow

import (
	"bytes"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	wm "go.mau.fi/whatsmeow"

	"github.com/fazer-ai/whatsapp-connector/internal/protocol"
)

func TestTheFirstLinkInATextIsTheOneAPreviewIsDrawnFor(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ text, want string }{
		{"veja https://gti.net.br/planos.", "https://gti.net.br/planos"},
		{"(https://exemplo.com/a?b=1), e http://outro.com", "https://exemplo.com/a?b=1"},
		{"*https://exemplo.com/oferta*", "https://exemplo.com/oferta"},
		{"sem link nenhum", ""},
		{"www.exemplo.com sem esquema", ""},
		{"https:// quebrado", ""},
	} {
		t.Run(tc.text, func(t *testing.T) {
			t.Parallel()
			if got := firstLink(tc.text); got != tc.want {
				t.Fatalf("firstLink(%q) = %q, want %q", tc.text, got, tc.want)
			}
		})
	}
}

// A preview is fetched from the public internet only: the link is something a person
// typed, and a preview of an internal address would put whatever answers there in a chat.
func TestAPreviewIsFetchedFromThePublicInternetOnly(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		address string
		public  bool
	}{
		{"8.8.8.8", true},
		{"2606:4700:4700::1111", true},
		{"127.0.0.1", false},
		{"10.1.2.3", false},
		{"172.16.1.1", false},
		{"192.168.0.10", false},
		{"100.64.0.7", false},
		{"169.254.169.254", false},
		{"0.0.0.0", false},
		{"::1", false},
		{"fd00:ec2::254", false},
		{"::ffff:192.168.0.10", false},
	} {
		if got := publicAddress(netip.MustParseAddr(tc.address)); got != tc.public {
			t.Errorf("publicAddress(%s) = %v, want %v", tc.address, got, tc.public)
		}
	}

	server := httptest.NewServer(previewSite(t))
	t.Cleanup(server.Close)
	if _, err := readLinkPage(t.Context(), linkPreviewClient, server.URL+"/page"); !errors.Is(err, errPrivateAddress) {
		t.Fatalf("a page on the loopback was fetched: %v", err)
	}
}

// What reaches the wire for a text with a link: the extended shape with the page's title,
// description, a small picture inside the message and the large one uploaded as a link
// thumbnail.
func TestATextWithALinkGoesOutWithThePagePreview(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(previewSite(t))
	t.Cleanup(server.Close)
	session, sent, uploads := previewSession(t, server)
	uploads.answer(&wm.UploadResponse{
		DirectPath: "/o1/v/t62.36244-24/thumb", MediaKey: []byte("key"),
		FileSHA256: []byte("sha"), FileEncSHA256: []byte("enc"),
	}, nil)

	link := server.URL + "/page"
	sendText(t, session, "Segue o orçamento: "+link+".")

	extended := sent.message.GetExtendedTextMessage()
	if extended == nil {
		t.Fatalf("the text went out without the shape that carries a preview: %v", sent.message)
	}
	if extended.GetText() != "Segue o orçamento: "+link+"." || extended.GetMatchedText() != link {
		t.Fatalf("text %q, matched %q", extended.GetText(), extended.GetMatchedText())
	}
	if extended.GetTitle() != "Planos GTI & Cia" || extended.GetDescription() != "Internet e suporte para a sua empresa" {
		t.Fatalf("title %q, description %q", extended.GetTitle(), extended.GetDescription())
	}
	if len(extended.GetJPEGThumbnail()) == 0 {
		t.Fatal("the card has no picture inside the message")
	}
	if extended.GetThumbnailDirectPath() != "/o1/v/t62.36244-24/thumb" || string(extended.GetMediaKey()) != "key" {
		t.Fatalf("the uploaded picture is not on the card: %q", extended.GetThumbnailDirectPath())
	}
	if extended.GetThumbnailWidth() != previewLargeSide || extended.GetThumbnailHeight() != previewLargeSide/2 {
		t.Fatalf("large picture %dx%d, want it scaled to %d wide keeping its shape",
			extended.GetThumbnailWidth(), extended.GetThumbnailHeight(), previewLargeSide)
	}
	uploads.mu.Lock()
	kind := uploads.lastKind
	uploads.mu.Unlock()
	if kind != wm.MediaLinkThumbnail {
		t.Fatalf("the picture was uploaded as %q", kind)
	}
}

// A preview is decoration: a page that cannot be read sends the text as it would have
// gone without one, and the send succeeds.
func TestALinkWithNoPreviewStillGoesOut(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(previewSite(t))
	t.Cleanup(server.Close)

	for _, path := range []string{"/missing", "/untitled", "/file.pdf"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()

			session, sent, uploads := previewSession(t, server)
			sendText(t, session, "olha "+server.URL+path)

			if sent.message.GetConversation() != "olha "+server.URL+path {
				t.Fatalf("the text did not go out plain: %v", sent.message)
			}
			if uploads.count() != 0 {
				t.Fatalf("%d picture(s) uploaded for a link with no preview", uploads.count())
			}
		})
	}
}

// A picture the upload refuses leaves the card with the small one it already has.
func TestAPreviewWhoseUploadFailsKeepsItsSmallPicture(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(previewSite(t))
	t.Cleanup(server.Close)
	session, sent, uploads := previewSession(t, server)
	uploads.answer(nil, errors.New("upload failed: 500"))

	sendText(t, session, server.URL+"/page")

	extended := sent.message.GetExtendedTextMessage()
	if extended.GetTitle() == "" || len(extended.GetJPEGThumbnail()) == 0 {
		t.Fatalf("the card lost its title or its small picture: %v", extended)
	}
	if extended.GetThumbnailDirectPath() != "" {
		t.Fatalf("a failed upload left a path on the card: %q", extended.GetThumbnailDirectPath())
	}
}

func previewSession(t *testing.T, server *httptest.Server) (*Session, *wire, *uploads) {
	t.Helper()

	session, _, sent := outboundSession(t)
	session.previewHTTP = server.Client()
	onTheWire := &wire{}
	session.handOver = onTheWire.hand
	return session, onTheWire, sent
}

func sendText(t *testing.T, session *Session, body string) {
	t.Helper()

	content, err := json.Marshal(map[string]string{"type": "text", "body": body})
	if err != nil {
		t.Fatal(err)
	}
	payload := `{"message_id":"3EB0","to":{"kind":"phone","id":"5511999990002"},"content":` + string(content) + `}`
	if _, err := session.send(t.Context(), &protocol.Command{
		Type: protocol.CommandMessageSend, Payload: json.RawMessage(payload),
	}); err != nil {
		t.Fatalf("send: %v", err)
	}
}

// previewSite serves a page with Open Graph tags and a picture under a relative address,
// one with no title, a file that is not a page, and nothing at all.
func previewSite(t *testing.T) http.Handler {
	t.Helper()

	picture := image.NewRGBA(image.Rect(0, 0, 1200, 600))
	for x := range 1200 {
		picture.Set(x, x/2, color.RGBA{R: 200, A: 255})
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, picture); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/page", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>Fallback</title>
			<meta property="og:title" content="Planos GTI &amp; Cia">
			<meta name="description" content="  Internet e
				suporte para a sua empresa ">
			<meta property="og:image" content="/img/card.png">
			</head><body><meta property="og:title" content="not this one"></body></html>`))
	})
	mux.HandleFunc("/untitled", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><head></head><body>nada</body></html>`))
	})
	mux.HandleFunc("/file.pdf", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		_, _ = w.Write([]byte("%PDF-1.7"))
	})
	mux.HandleFunc("/img/card.png", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(encoded.Bytes())
	})
	return mux
}
