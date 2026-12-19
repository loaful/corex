package amq

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/loaful/corex/internal/fsutil"
)

// These read amq's on-disk mailbox format, which the adapter does not own:
//
//   - agents/<h>/inbox/{new,cur}/<id>.md: undrained and drained mail;
//     dlq/{new,cur}/<id>.md: dead-lettered; outbox/sent/<id>.md: sent.
//   - A message is a JSON header between "---json" and "---" lines (schema 1:
//     id, from, to, thread, subject, created, labels), then the body.
//   - agents/<h>/receipts/<id>__<consumer>__<stage>.json: schema 1 receipts
//     (msg_id, thread, sender, consumer, stage, emitted_at); amq 0.x writes
//     stage "drained".
//
// Nothing here takes a lock or writes: amq renames files into place, so a
// reader sees a whole file or none.

// MailboxSchema is the version of amq's message header and receipt format
// that ReadHeader and ReadReceipt understand. Another is an error, so a change
// in amq shows as decode errors rather than as wrong states.
const MailboxSchema = 1

// Header is a message's header. The body is never read.
type Header struct {
	Schema  int       `json:"schema"`
	ID      string    `json:"id"`
	From    string    `json:"from"`
	To      []string  `json:"to"`
	Thread  string    `json:"thread"`
	Subject string    `json:"subject"`
	Created time.Time `json:"created"`
	Labels  []string  `json:"labels"`
	// Priority is urgent, normal, or low; amq reads a missing one as normal.
	Priority string `json:"priority,omitempty"`
	Kind     string `json:"kind,omitempty"`
	// Notify is wake or passive; amq reads a missing one as wake.
	Notify string `json:"notify,omitempty"`
	// ReplyBy and NewsBy are optional follow-up / news deadlines written by
	// amq send/reply when --follow-up or --news-within is set.
	ReplyBy *time.Time `json:"reply_by,omitempty"`
	NewsBy  *time.Time `json:"news_by,omitempty"`
	// Refs are the messages this one names: the one a reply answers, the
	// original of a delivery again.
	Refs []string `json:"refs,omitempty"`
	// Context is the sender's context object, of which only the adapter's
	// own key is read (ContextOf).
	Context map[string]json.RawMessage `json:"context,omitempty"`
}

// Passive reports whether the message asks for passive delivery rather than a
// waking doorbell.
func (h Header) Passive() bool { return h.Notify == "passive" }

// ContextOf decodes the value under key in the header's context into v;
// ok is false when there is none or it does not decode.
func (h Header) ContextOf(key string, v any) bool {
	raw, ok := h.Context[key]
	return ok && json.Unmarshal(raw, v) == nil
}

// SystemLabel marks mail the adapter sends in an agent's name (a report, a
// notice): the agent did not write it, so it is never bounced to it.
const SystemLabel = "corex"

// System reports whether the adapter sent the message.
func (h Header) System() bool { return slices.Contains(h.Labels, SystemLabel) }

// MaxMessage is the largest message file amq reads (its format.MaxMessageSize);
// a header is read within it, however long.
const MaxMessage = 10 << 20

// readHeader decodes a message header the way amq does: a "---json" line
// (a CR before its newline allowed), then one JSON object, then "---". It
// reads no further than the header.
func readHeader(r io.Reader) (Header, error) {
	return readMessage(r, nil)
}

// headerReaders are the buffered readers message reads share: a read takes
// one for its length and puts it back, so a gate reading many headers
// allocates no buffer for each.
var headerReaders = sync.Pool{New: func() any { return bufio.NewReader(nil) }}

// readMessage reads a message's header from r and, when body is not nil,
// calls it with the header and a reader positioned at the body (just after
// the closing "---"), valid only during the call.
func readMessage(r io.Reader, body func(Header, io.Reader) error) (Header, error) {
	br := headerReaders.Get().(*bufio.Reader)
	defer func() {
		br.Reset(nil)
		headerReaders.Put(br)
	}()
	br.Reset(io.LimitReader(r, MaxMessage))
	if ok, err := readOpeningFence(br); err != nil {
		return Header{}, err
	} else if !ok {
		return Header{}, errors.New("message has no JSON header")
	}
	dec := json.NewDecoder(br)
	var h Header
	if err := dec.Decode(&h); err != nil {
		return Header{}, fmt.Errorf("decode message header: %w", err)
	}
	// What the decoder read past the object, then the rest of br: the
	// closing fence, then the body.
	rest := headerRest{buffered: dec.Buffered(), br: br}
	for {
		b, err := rest.ReadByte()
		if err != nil {
			return Header{}, errors.New("message header is not closed")
		}
		if b == ' ' || b == '\t' || b == '\r' || b == '\n' {
			continue
		}
		if b != '-' {
			return Header{}, errors.New("message header is not closed")
		}
		var tail [2]byte
		if _, err := io.ReadFull(&rest, tail[:]); err != nil || tail != [2]byte{'-', '-'} {
			return Header{}, errors.New("message header is not closed")
		}
		if body == nil {
			return h, nil
		}
		return h, body(h, &rest)
	}
}

// readOpeningFence reads the first line of a message from br, however long,
// reporting whether it is "---json" with only CRs before its newline (or
// the end), as amq writes it.
func readOpeningFence(br *bufio.Reader) (bool, error) {
	ok, first := true, true
	for {
		chunk, err := br.ReadSlice('\n')
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, bufio.ErrBufferFull) {
			return false, err
		}
		if first {
			// A buffer holds far more than the fence: it is all in the first chunk.
			var found bool
			chunk, found = bytes.CutPrefix(chunk, []byte("---json"))
			ok, first = found, false
		}
		if len(bytes.TrimRight(chunk, "\r\n")) > 0 {
			ok = false
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return ok, nil
		}
	}
}

// headerRest reads what follows a message's JSON header: the bytes the
// decoder buffered past it, then the rest of br.
type headerRest struct {
	buffered io.Reader
	br       *bufio.Reader
}

func (r *headerRest) Read(p []byte) (int, error) {
	if r.buffered != nil {
		n, err := r.buffered.Read(p)
		if errors.Is(err, io.EOF) {
			r.buffered, err = nil, nil
		}
		if n > 0 || err != nil {
			return n, err
		}
	}
	return r.br.Read(p)
}

func (r *headerRest) ReadByte() (byte, error) {
	var b [1]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return 0, err
	}
	return b[0], nil
}

// ReadMessageBody reads the full header and body of message id in handle's
// box (bounded by MaxMessage), checking MailboxSchema and stripping the single
// newline after the closing "---" header fence (and DLQ envelope for DLQ boxes).
func ReadMessageBody(root, handle string, box Box, id string) (Header, []byte, error) {
	path := filepath.Join(root, "agents", handle, filepath.FromSlash(string(box)), id+".md")
	var r io.Reader
	if box == BoxDLQNew || box == BoxDLQCur {
		b, err := os.ReadFile(path)
		if err != nil {
			return Header{}, nil, err
		}
		rest, ok := bytes.CutPrefix(b, []byte("---\n"))
		if !ok {
			return Header{}, nil, errors.New("dead letter has no envelope")
		}
		_, original, ok := bytes.Cut(rest, []byte("\n---\n"))
		if !ok {
			return Header{}, nil, errors.New("dead letter envelope is not closed")
		}
		r = bytes.NewReader(original)
	} else {
		f, err := os.Open(path)
		if err != nil {
			return Header{}, nil, err
		}
		defer f.Close()
		r = f
	}
	var b []byte
	h, err := readMessage(r, func(h Header, rest io.Reader) (err error) {
		if h.Schema != MailboxSchema {
			return fmt.Errorf("message %s has header schema %d; this corex build reads schema %d", path, h.Schema, MailboxSchema)
		}
		b, err = io.ReadAll(rest)
		return err
	})
	if err != nil {
		return Header{}, nil, err
	}
	if bytes.HasPrefix(b, []byte("\r\n")) {
		b = b[2:]
	} else if bytes.HasPrefix(b, []byte("\n")) {
		b = b[1:]
	}
	return h, b, nil
}

// P2PThread is amq's default thread for single-recipient mail between from and to.
func P2PThread(from string, to []string) string {
	parties := make([]string, 0, 1+len(to))
	parties = append(parties, from)
	parties = append(parties, to...)
	slices.Sort(parties)
	return "p2p/" + strings.Join(parties, "__")
}

// ReplySubject is amq's default subject for a reply to a message whose subject
// is orig.
func ReplySubject(orig string) string {
	s := strings.TrimSpace(orig)
	switch {
	case s == "":
		return "Re: (no subject)"
	case strings.HasPrefix(strings.ToLower(s), "re:"):
		return s
	default:
		return "Re: " + s
	}
}

// BodyPrefix is at most max bytes of the body of message id in handle's
// box: enough for a list's snippet, never the whole of a large message.
func BodyPrefix(root, handle string, box Box, id string, max int) (string, error) {
	f, err := os.Open(filepath.Join(root, "agents", handle, filepath.FromSlash(string(box)), id+".md"))
	if err != nil {
		return "", err
	}
	defer f.Close()
	var b []byte
	_, err = readMessage(f, func(_ Header, rest io.Reader) (err error) {
		b, err = io.ReadAll(io.LimitReader(rest, int64(max)))
		return err
	})
	return string(b), err
}

func parseHeader(b []byte) (Header, error) { return readHeader(bytes.NewReader(b)) }

// Box is a directory of handle's mailbox that holds messages.
type Box string

const (
	BoxUnread  Box = "inbox/new"
	BoxDrained Box = "inbox/cur"
	BoxDLQNew  Box = "dlq/new"
	BoxDLQCur  Box = "dlq/cur"
	BoxSent    Box = "outbox/sent"
)

// IDs lists the ids of the messages in handle's box, sorted. A missing box has
// none.
func IDs(root, handle string, box Box) ([]string, error) {
	return messageIDs(filepath.Join(root, "agents", handle, filepath.FromSlash(string(box))))
}

// ReadHeader reads the header of message id in handle's box, which must be
// of MailboxSchema.
func ReadHeader(root, handle string, box Box, id string) (Header, error) {
	return ReadFileHeader(filepath.Join(root, "agents", handle, filepath.FromSlash(string(box)), id+".md"))
}

// ReadFileHeader reads a message header at path, checking MailboxSchema.
func ReadFileHeader(path string) (Header, error) {
	h, _, err := readFileHeader(path, false)
	return h, err
}

// ReadHeaderKeyed is ReadHeader, also naming the version of the file it
// read (fsutil.FileKey), taken from the file it read.
func ReadHeaderKeyed(root, handle string, box Box, id string) (Header, fsutil.FileKey, error) {
	return readFileHeader(filepath.Join(root, "agents", handle, filepath.FromSlash(string(box)), id+".md"), true)
}

func readFileHeader(path string, keyed bool) (Header, fsutil.FileKey, error) {
	f, err := os.Open(path)
	if err != nil {
		return Header{}, fsutil.FileKey{}, err
	}
	defer f.Close()
	var key fsutil.FileKey
	if keyed {
		if key, err = fsutil.FileKeyOf(f); err != nil {
			return Header{}, fsutil.FileKey{}, err
		}
	}
	h, err := readHeader(f)
	if err == nil && h.Schema != MailboxSchema {
		err = fmt.Errorf("message %s has header schema %d; this corex build reads schema %d", path, h.Schema, MailboxSchema)
	}
	return h, key, err
}

// Receipt is amq's record of what happened to a message in a consumer's
// mailbox.
type Receipt struct {
	Schema    int       `json:"schema"`
	MsgID     string    `json:"msg_id"`
	Thread    string    `json:"thread"`
	Sender    string    `json:"sender"`
	Consumer  string    `json:"consumer"`
	Stage     string    `json:"stage"`
	EmittedAt time.Time `json:"emitted_at"`
}

// Receipts lists the receipt files of handle's mailbox, sorted.
func Receipts(root, handle string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(root, "agents", handle, "receipts"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json") && strings.Contains(e.Name(), "__") && e.Type().IsRegular() {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

// ReadReceipt reads one receipt Receipts listed.
func ReadReceipt(root, handle, name string) (Receipt, error) {
	b, err := os.ReadFile(filepath.Join(root, "agents", handle, "receipts", name))
	if err != nil {
		return Receipt{}, err
	}
	var r Receipt
	if err := json.Unmarshal(b, &r); err != nil {
		return Receipt{}, fmt.Errorf("decode receipt %s: %w", name, err)
	}
	if r.Schema != MailboxSchema {
		return Receipt{}, fmt.Errorf("receipt %s of %s has schema %d; this corex build reads schema %d", name, handle, r.Schema, MailboxSchema)
	}
	return r, nil
}

// ReadDLQHeader reads the header of the message dead-lettered as dlqID in
// handle's box: amq wraps the original file in an envelope of its own.
func ReadDLQHeader(root, handle string, box Box, dlqID string) (Header, error) {
	b, err := os.ReadFile(filepath.Join(root, "agents", handle, filepath.FromSlash(string(box)), dlqID+".md"))
	if err != nil {
		return Header{}, err
	}
	rest, ok := bytes.CutPrefix(b, []byte("---\n"))
	if !ok {
		return Header{}, errors.New("dead letter has no envelope")
	}
	_, original, ok := bytes.Cut(rest, []byte("\n---\n"))
	if !ok {
		return Header{}, errors.New("dead letter envelope is not closed")
	}
	h, err := parseHeader(original)
	if err == nil && h.Schema != MailboxSchema {
		err = fmt.Errorf("dead letter %s of %s has header schema %d", dlqID, handle, h.Schema)
	}
	return h, err
}

// ReminderNoticeIDs returns any deterministic follow-up or news-within notice
// IDs armed on disk for request reqID in handle's follow-ups directory.
func ReminderNoticeIDs(root, handle, reqID string) []string {
	if reqID == "" {
		return nil
	}
	dir := filepath.Join(root, "agents", handle, "follow-ups")
	var ids []string
	for _, ext := range []string{".json", ".news"} {
		b, err := os.ReadFile(filepath.Join(dir, reqID+ext))
		if err != nil {
			continue
		}
		var doc struct {
			NoticeID string `json:"notice_id"`
		}
		if json.Unmarshal(b, &doc) == nil && doc.NoticeID != "" && !slices.Contains(ids, doc.NoticeID) {
			ids = append(ids, doc.NoticeID)
		}
	}
	return ids
}
