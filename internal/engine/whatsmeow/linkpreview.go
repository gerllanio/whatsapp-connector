package whatsmeow

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	// The formats a page's picture comes in, registered with image.Decode.
	_ "image/gif"
	_ "image/png"

	xdraw "golang.org/x/image/draw"
	// WebP, which most sites serve their Open Graph picture in now, registered the same way.
	_ "golang.org/x/image/webp"
	"golang.org/x/net/html"
	"golang.org/x/net/html/charset"

	wm "go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

// Link previews: the card a phone draws under a text that carries a link, with the
// page's title, description and picture.
//
// WhatsApp does not build that card. The sending device does, from the page, and the
// recipient only renders what it was handed, so a text sent without one arrives as a
// bare link however the page is marked up. This is the sending device's half of it:
// read the page's Open Graph tags, scale its picture, upload the large copy the way a
// phone does, and send the text in the extended shape that carries all of it.
//
// A preview is decoration. Every way it can fail -- a page that does not answer, one
// with no title, a picture that will not decode, an upload WhatsApp refuses -- sends the
// text as it would have gone without it, and none of them fails the send.
const (
	// previewWait bounds the whole preview: page, picture and upload. A send waits for
	// it, so it is short; a page slower than this goes out as a bare link.
	previewWait = 6 * time.Second
	// previewPageMax is how much of a page is read looking for its tags. They live in
	// the head, which is near the top of any page that has them.
	previewPageMax = 512 << 10
	// previewPictureMax is the largest picture fetched, and previewPixelsMax the most
	// pixels one may decode to, which is what keeps a small file that claims enormous
	// dimensions from being decoded at all.
	previewPictureMax = 5 << 20
	previewPixelsMax  = 40_000_000
	// The inline copy rides in the message and is what a recipient sees before the
	// large one arrives; the large one is uploaded and is what fills the card.
	previewInlineSide    = 160
	previewInlineQuality = 60
	previewLargeSide     = 720
	previewLargeQuality  = 80
	// What a title and a description are cut to, in characters.
	previewTitleMax       = 200
	previewDescriptionMax = 300
	// previewRedirectsMax is how many redirects a page or picture may take.
	previewRedirectsMax = 5
	// previewAgent is the agent a page is asked under. Sites that hand their tags only
	// to the link-preview fetchers they know answer this one with them, because it is
	// what the phones themselves send.
	previewAgent = "WhatsApp/2.24.6.77 A"
)

var (
	errNoPreview      = errors.New("whatsmeow: the link has no preview")
	errPrivateAddress = errors.New("whatsmeow: a preview is fetched only from the public internet")
)

// previewLink is a link as a person types it into a message.
var previewLink = regexp.MustCompile(`https?://[^\s<>"']+`)

// firstLink is the link a preview is drawn for: the first one in the text, the way a
// phone picks it, without the punctuation that ends the sentence around it.
func firstLink(text string) string {
	link := strings.TrimRight(previewLink.FindString(text), ".,;:!?)]}*_~")
	parsed, err := url.Parse(link)
	if err != nil || parsed.Host == "" {
		return ""
	}
	return link
}

// withLinkPreview returns the message with a preview of the first link its text
// carries, or the message unchanged when it carries none or the preview fails.
func (s *Session) withLinkPreview(ctx context.Context, message *waE2E.Message) *waE2E.Message {
	extended := message.GetExtendedTextMessage()
	text := message.GetConversation()
	if extended != nil {
		text = extended.GetText()
	}
	link := firstLink(text)
	if link == "" {
		return message
	}

	building, cancel := context.WithTimeout(ctx, previewWait)
	defer cancel()
	page, err := readLinkPage(building, s.linkPreviewClient(), link)
	if err != nil {
		// The error names the link, which is part of the body, so only that a preview
		// was skipped is logged.
		s.log.Debug().Msg("sending a link without a preview")
		return message
	}

	if extended == nil {
		extended = &waE2E.ExtendedTextMessage{Text: proto.String(text)}
	}
	extended.MatchedText = proto.String(link)
	extended.Title = proto.String(page.title)
	if page.description != "" {
		extended.Description = proto.String(page.description)
	}
	extended.PreviewType = waE2E.ExtendedTextMessage_NONE.Enum()
	if page.picture != nil {
		s.attachPicture(building, extended, page.picture)
	}
	return &waE2E.Message{ExtendedTextMessage: extended}
}

// attachPicture puts the page's picture on the card: a small copy inside the message,
// and a large one uploaded for the card to show. Without the upload the card still has
// the small one.
func (s *Session) attachPicture(ctx context.Context, extended *waE2E.ExtendedTextMessage, picture image.Image) {
	inline, _, err := jpegOf(picture, previewInlineSide, previewInlineQuality)
	if err != nil {
		return
	}
	extended.JPEGThumbnail = inline

	large, bounds, err := jpegOf(picture, previewLargeSide, previewLargeQuality)
	if err != nil {
		return
	}
	uploaded, err := s.upload(ctx, wm.MediaLinkThumbnail, bytes.NewReader(large))
	if err != nil {
		s.log.Debug().Err(err).Msg("sending a link preview without its large picture")
		return
	}
	extended.ThumbnailDirectPath = proto.String(uploaded.DirectPath)
	extended.ThumbnailSHA256 = uploaded.FileSHA256
	extended.ThumbnailEncSHA256 = uploaded.FileEncSHA256
	extended.MediaKey = uploaded.MediaKey
	extended.MediaKeyTimestamp = proto.Int64(time.Now().Unix())
	extended.ThumbnailWidth = proto.Uint32(uint32(bounds.Dx()))  //nolint:gosec // at most previewLargeSide
	extended.ThumbnailHeight = proto.Uint32(uint32(bounds.Dy())) //nolint:gosec // at most previewLargeSide
}

func (s *Session) linkPreviewClient() *http.Client {
	if s.previewHTTP != nil {
		return s.previewHTTP
	}
	return linkPreviewClient
}

// linkPage is what a preview is drawn from.
type linkPage struct {
	title       string
	description string
	picture     image.Image
}

// readLinkPage reads the page behind a link for its title, description and picture. A
// page with no title has no preview; one whose picture cannot be had has one without.
func readLinkPage(ctx context.Context, client *http.Client, link string) (*linkPage, error) {
	response, err := getForPreview(ctx, client, link, "text/html,application/xhtml+xml")
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()

	kind := response.Header.Get("Content-Type")
	if !strings.Contains(kind, "html") {
		return nil, fmt.Errorf("%w: the link is not a page", errNoPreview)
	}
	page, err := charset.NewReader(io.LimitReader(response.Body, previewPageMax), kind)
	if err != nil {
		return nil, fmt.Errorf("read the page: %w", err)
	}
	tags := headTags(page)

	title := firstTag(tags, "og:title", "twitter:title", "title")
	if title == "" {
		return nil, fmt.Errorf("%w: the page has no title", errNoPreview)
	}
	found := &linkPage{
		title:       clip(title, previewTitleMax),
		description: clip(firstTag(tags, "og:description", "twitter:description", "description"), previewDescriptionMax),
	}
	if source := firstTag(tags, "og:image:secure_url", "og:image", "og:image:url", "twitter:image", "twitter:image:src"); source != "" {
		// Relative to where the page ended up, which after a redirect is not the link.
		if address, err := response.Request.URL.Parse(source); err == nil {
			found.picture, _ = readPicture(ctx, client, address.String())
		}
	}
	return found, nil
}

// readPicture fetches and decodes a page's picture, refusing one too large to fetch or
// to decode.
func readPicture(ctx context.Context, client *http.Client, address string) (image.Image, error) {
	response, err := getForPreview(ctx, client, address, "image/*")
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()

	data, err := io.ReadAll(io.LimitReader(response.Body, previewPictureMax+1))
	if err != nil {
		return nil, fmt.Errorf("read the picture: %w", err)
	}
	if len(data) > previewPictureMax {
		return nil, fmt.Errorf("%w: the picture is too large", errNoPreview)
	}
	config, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("read the picture: %w", err)
	}
	if config.Width*config.Height > previewPixelsMax {
		return nil, fmt.Errorf("%w: the picture has too many pixels", errNoPreview)
	}
	picture, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("decode the picture: %w", err)
	}
	return picture, nil
}

func getForPreview(ctx context.Context, client *http.Client, address, accept string) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("build the request: %w", err)
	}
	request.Header.Set("User-Agent", previewAgent)
	request.Header.Set("Accept", accept)
	request.Header.Set("Accept-Language", "pt-BR,pt;q=0.9,en;q=0.8")
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("fetch: %w", err)
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		_ = response.Body.Close()
		return nil, fmt.Errorf("%w: answered %d", errNoPreview, response.StatusCode)
	}
	return response, nil
}

// headTags collects the meta tags a preview reads, and the page's title, from the head.
// The first of each wins, the way the phones read them.
func headTags(page io.Reader) map[string]string {
	tags := map[string]string{}
	tokens := html.NewTokenizer(page)
	inTitle := false
	for {
		switch tokens.Next() {
		case html.ErrorToken:
			return tags
		case html.StartTagToken, html.SelfClosingTagToken:
			name, hasAttributes := tokens.TagName()
			switch string(name) {
			case "body":
				return tags
			case "title":
				inTitle = true
			case "meta":
				if hasAttributes {
					keepMeta(tokens, tags)
				}
			}
		case html.EndTagToken:
			name, _ := tokens.TagName()
			switch string(name) {
			case "head":
				return tags
			case "title":
				inTitle = false
			}
		case html.TextToken:
			if inTitle {
				if _, seen := tags["title"]; !seen {
					tags["title"] = string(tokens.Text())
				}
			}
		case html.CommentToken, html.DoctypeToken:
		}
	}
}

// keepMeta records a meta tag's content under its property, or its name when it has no
// property.
func keepMeta(tokens *html.Tokenizer, tags map[string]string) {
	var key, content string
	for {
		name, value, more := tokens.TagAttr()
		switch string(name) {
		case "property", "name":
			if key == "" {
				key = strings.ToLower(strings.TrimSpace(string(value)))
			}
		case "content":
			content = string(value)
		}
		if !more {
			break
		}
	}
	if _, seen := tags[key]; key != "" && key != "title" && !seen {
		tags[key] = content
	}
}

func firstTag(tags map[string]string, keys ...string) string {
	for _, key := range keys {
		if value := strings.Join(strings.Fields(html.UnescapeString(tags[key])), " "); value != "" {
			return value
		}
	}
	return ""
}

// clip cuts text to at most limit characters, on a character boundary.
func clip(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	return strings.TrimSpace(string([]rune(text)[:limit-1])) + "…"
}

// jpegOf scales a picture down until its longer side is at most side, never up, and
// encodes it.
func jpegOf(picture image.Image, side, quality int) ([]byte, image.Rectangle, error) {
	source := picture.Bounds()
	width, height := source.Dx(), source.Dy()
	if width == 0 || height == 0 {
		return nil, image.Rectangle{}, fmt.Errorf("%w: the picture is empty", errNoPreview)
	}
	if longer := max(width, height); longer > side {
		width = max(1, width*side/longer)
		height = max(1, height*side/longer)
	}
	bounds := image.Rect(0, 0, width, height)
	scaled := image.NewRGBA(bounds)
	xdraw.CatmullRom.Scale(scaled, bounds, picture, source, xdraw.Src, nil)

	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, scaled, &jpeg.Options{Quality: quality}); err != nil {
		return nil, image.Rectangle{}, fmt.Errorf("encode the picture: %w", err)
	}
	return encoded.Bytes(), bounds, nil
}

// linkPreviewClient fetches pages and pictures for previews.
//
// The link comes from a message somebody typed, so unlike a file the client hands over
// -- which lives next to this connector, on its own network, and which fetchTransport
// is built to reach -- it has no business on the private network: a preview of an
// internal address would put whatever answers there into a WhatsApp chat. Checked on the
// address actually dialled, which covers a name that resolves to one and every redirect.
var linkPreviewClient = &http.Client{
	Transport: &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   previewWait,
			KeepAlive: 30 * time.Second,
			Control:   refuseNonPublicAddress,
		}).DialContext,
		ForceAttemptHTTP2:   true,
		MaxIdleConns:        16,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: previewWait,
	},
	CheckRedirect: func(request *http.Request, via []*http.Request) error {
		if len(via) >= previewRedirectsMax {
			return fmt.Errorf("%w: too many redirects", errNoPreview)
		}
		if request.URL.Scheme != "http" && request.URL.Scheme != "https" {
			return fmt.Errorf("%w: a redirect off the web", errNoPreview)
		}
		return nil
	},
}

func refuseNonPublicAddress(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		host = address
	}
	parsed, err := netip.ParseAddr(host)
	if err != nil || !publicAddress(parsed) {
		return fmt.Errorf("%w: %s", errPrivateAddress, host)
	}
	return nil
}

// sharedAddressSpace is 100.64.0.0/10, carrier-grade NAT and Tailscale: private in all
// but name, and not covered by netip's IsPrivate.
var sharedAddressSpace = netip.MustParsePrefix("100.64.0.0/10")

// publicAddress reports whether an address is on the public internet.
func publicAddress(address netip.Addr) bool {
	unmapped := address.Unmap()
	return unmapped.IsGlobalUnicast() && !unmapped.IsPrivate() &&
		!sharedAddressSpace.Contains(unmapped) && !refusedAddress(unmapped)
}
