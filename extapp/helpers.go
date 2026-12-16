package extapp

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"regexp"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/net/html/charset"
)

func encodeB64(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return base64.StdEncoding.EncodeToString(b)
}

func decodeB64(s string) ([]byte, error) {
	if s == "" {
		return nil, nil
	}
	return base64.StdEncoding.DecodeString(s)
}

func decodeBase64URL(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	if b, err := base64.RawURLEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.URLEncoding.DecodeString(s)
}

func extWordDecoder() *mime.WordDecoder {
	return &mime.WordDecoder{CharsetReader: charset.NewReaderLabel}
}

func parseAddressList(raw string) []Address {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	parser := &mail.AddressParser{WordDecoder: extWordDecoder()}
	list, err := parser.ParseList(raw)
	if err != nil {
		if a, err2 := parser.Parse(raw); err2 == nil {
			return []Address{{Name: decodeMIMEWord(a.Name), Email: a.Address}}
		}
		return []Address{{Email: decodeMIMEWord(raw)}}
	}
	out := make([]Address, 0, len(list))
	for _, a := range list {
		out = append(out, Address{Name: decodeMIMEWord(a.Name), Email: a.Address})
	}
	return out
}

func randomBoundary(prefix string) string {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err == nil {
		return prefix + "_" + hex.EncodeToString(raw[:])
	}
	return fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
}

func wrapBase6476(s string) string {
	cleaned := strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, s)
	if len(cleaned) <= 76 {
		return cleaned
	}
	var b strings.Builder
	b.Grow(len(cleaned) + (len(cleaned)/76)*2)
	for i := 0; i < len(cleaned); i += 76 {
		if i > 0 {
			b.WriteString("\r\n")
		}
		end := i + 76
		if end > len(cleaned) {
			end = len(cleaned)
		}
		b.WriteString(cleaned[i:end])
	}
	return b.String()
}

func buildRFC2822Message(from string, req SendMessageRequest, includeBcc bool) []byte {
	var b strings.Builder
	b.WriteString("From: " + sanitizeHeaderValue(from) + "\r\n")
	if len(req.To) > 0 {
		b.WriteString("To: " + sanitizeHeaderValue(strings.Join(req.To, ", ")) + "\r\n")
	}
	if len(req.Cc) > 0 {
		b.WriteString("Cc: " + sanitizeHeaderValue(strings.Join(req.Cc, ", ")) + "\r\n")
	}
	if includeBcc && len(req.Bcc) > 0 {
		b.WriteString("Bcc: " + sanitizeHeaderValue(strings.Join(req.Bcc, ", ")) + "\r\n")
	}
	b.WriteString("Subject: " + mime.QEncoding.Encode("utf-8", sanitizeHeaderValue(req.Subject)) + "\r\n")
	if strings.TrimSpace(req.InReplyTo) != "" {
		b.WriteString("In-Reply-To: " + sanitizeHeaderValue(req.InReplyTo) + "\r\n")
	}
	b.WriteString("Date: " + time.Now().UTC().Format(time.RFC1123Z) + "\r\n")
	b.WriteString("MIME-Version: 1.0\r\n")

	if len(req.Attachments) == 0 {
		writeRFC2822Body(&b, req.TextBody, req.HTMLBody)
		return []byte(b.String())
	}

	mixedBoundary := randomBoundary("urmail_ext_mixed")
	b.WriteString("Content-Type: multipart/mixed; boundary=\"" + mixedBoundary + "\"\r\n\r\n")
	b.WriteString("--" + mixedBoundary + "\r\n")
	writeRFC2822Body(&b, req.TextBody, req.HTMLBody)

	for _, att := range req.Attachments {
		ct := strings.TrimSpace(att.ContentType)
		if ct == "" {
			ct = "application/octet-stream"
		}
		filename := sanitizeHeaderValue(att.Filename)
		if filename == "" {
			filename = "attachment"
		}
		b.WriteString("--" + mixedBoundary + "\r\n")
		b.WriteString("Content-Type: " + sanitizeHeaderValue(ct) + "; name=\"" + strings.ReplaceAll(filename, `"`, "") + "\"\r\n")
		b.WriteString("Content-Disposition: attachment; filename=\"" + strings.ReplaceAll(filename, `"`, "") + "\"\r\n")
		b.WriteString("Content-Transfer-Encoding: base64\r\n\r\n")
		b.WriteString(wrapBase6476(att.ContentB64) + "\r\n")
	}
	b.WriteString("--" + mixedBoundary + "--\r\n")
	return []byte(b.String())
}

func writeRFC2822Body(b *strings.Builder, textBody, htmlBody string) {
	if htmlBody != "" && textBody != "" {
		boundary := randomBoundary("urmail_ext_alt")
		b.WriteString("Content-Type: multipart/alternative; boundary=\"" + boundary + "\"\r\n\r\n")
		b.WriteString("--" + boundary + "\r\n")
		b.WriteString("Content-Type: text/plain; charset=UTF-8\r\nContent-Transfer-Encoding: base64\r\n\r\n")
		b.WriteString(wrapBase6476(base64.StdEncoding.EncodeToString([]byte(textBody))) + "\r\n")
		b.WriteString("--" + boundary + "\r\n")
		b.WriteString("Content-Type: text/html; charset=UTF-8\r\nContent-Transfer-Encoding: base64\r\n\r\n")
		b.WriteString(wrapBase6476(base64.StdEncoding.EncodeToString([]byte(htmlBody))) + "\r\n")
		b.WriteString("--" + boundary + "--\r\n")
	} else if htmlBody != "" {
		b.WriteString("Content-Type: text/html; charset=UTF-8\r\nContent-Transfer-Encoding: base64\r\n\r\n")
		b.WriteString(wrapBase6476(base64.StdEncoding.EncodeToString([]byte(htmlBody))) + "\r\n")
	} else {
		b.WriteString("Content-Type: text/plain; charset=UTF-8\r\nContent-Transfer-Encoding: base64\r\n\r\n")
		b.WriteString(wrapBase6476(base64.StdEncoding.EncodeToString([]byte(textBody))) + "\r\n")
	}
}

func sanitizeHeaderValue(v string) string {
	v = strings.ReplaceAll(v, "\r", " ")
	v = strings.ReplaceAll(v, "\n", " ")
	return strings.TrimSpace(v)
}

func parseRawRFC2822Detail(raw []byte, summary MessageSummary) MessageDetail {
	detail := MessageDetail{MessageSummary: summary}
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		detail.TextBody = string(raw)
		return detail
	}
	hdr := msg.Header
	if detail.Subject == "" || strings.Contains(detail.Subject, "=?") || !utf8.ValidString(detail.Subject) {
		if rawSubj := hdr.Get("Subject"); rawSubj != "" {
			detail.Subject = decodeMIMEWord(rawSubj)
		} else {
			detail.Subject = decodeMIMEWord(detail.Subject)
		}
	}
	if len(detail.From) == 0 || addressesNeedDecode(detail.From) {
		if rawFrom := hdr.Get("From"); rawFrom != "" {
			detail.From = parseAddressList(rawFrom)
		} else {
			normalizeAddressSlice(detail.From)
		}
	}
	if len(detail.To) == 0 || addressesNeedDecode(detail.To) {
		if rawTo := hdr.Get("To"); rawTo != "" {
			detail.To = parseAddressList(rawTo)
		} else {
			normalizeAddressSlice(detail.To)
		}
	}
	detail.Cc = parseAddressList(hdr.Get("Cc"))
	detail.Bcc = parseAddressList(hdr.Get("Bcc"))
	detail.ReplyTo = parseAddressList(hdr.Get("Reply-To"))
	if detail.MessageID == "" {
		detail.MessageID = strings.TrimSpace(hdr.Get("Message-Id"))
	}
	if detail.InReplyTo == "" {
		detail.InReplyTo = strings.TrimSpace(hdr.Get("In-Reply-To"))
	}
	if detail.Date == nil {
		if dt, err := hdr.Date(); err == nil {
			utc := dt.UTC()
			detail.Date = &utc
		}
	}

	ct := hdr.Get("Content-Type")
	cte := hdr.Get("Content-Transfer-Encoding")
	extractBodyParts(ct, cte, msg.Body, &detail, &mimeParseState{})
	return detail
}

var extEncodedWordRE = regexp.MustCompile(`(?i)=\?[^?\s]+\?[bBqQ]\?[^\s?]*\?=`)

func decodeMIMEWord(s string) string {
	if s == "" {
		return ""
	}
	dec := extWordDecoder()
	out, err := dec.DecodeHeader(s)
	if err != nil {
		out = extEncodedWordRE.ReplaceAllStringFunc(s, func(word string) string {
			decoded, err := dec.Decode(word)
			if err != nil {
				return word
			}
			return decoded
		})
	}
	if !utf8.ValidString(out) {
		if r, err := charset.NewReaderLabel("gb18030", strings.NewReader(out)); err == nil {
			if decoded, readErr := io.ReadAll(r); readErr == nil && utf8.Valid(decoded) {
				out = string(decoded)
			}
		}
	}
	return out
}

func addressesNeedDecode(addrs []Address) bool {
	for _, a := range addrs {
		if strings.Contains(a.Name, "=?") || strings.Contains(a.Email, "=?") || !utf8.ValidString(a.Name) || !utf8.ValidString(a.Email) {
			return true
		}
	}
	return false
}

func normalizeAddressSlice(addrs []Address) {
	for i := range addrs {
		if strings.Contains(addrs[i].Name, "=?") || !utf8.ValidString(addrs[i].Name) {
			addrs[i].Name = decodeMIMEWord(addrs[i].Name)
		}
		if strings.Contains(addrs[i].Email, "=?") || !utf8.ValidString(addrs[i].Email) {
			addrs[i].Email = decodeMIMEWord(addrs[i].Email)
		}
	}
}

// decodeIMAPModifiedUTF7 decodes IMAP4rev1 modified UTF-7 folder names (RFC 3501 Section 5.1.3).
// On any malformed escape sequence, it returns the original input unchanged.
func decodeIMAPModifiedUTF7(name string) string {
	if !strings.Contains(name, "&") {
		return name
	}
	var out strings.Builder
	rest := name
	for len(rest) > 0 {
		idx := strings.IndexByte(rest, '&')
		if idx < 0 {
			out.WriteString(rest)
			break
		}
		out.WriteString(rest[:idx])
		rest = rest[idx+1:]
		end := strings.IndexByte(rest, '-')
		if end < 0 {
			return name
		}
		if end == 0 {
			out.WriteByte('&')
			rest = rest[1:]
			continue
		}
		raw, err := base64.RawStdEncoding.DecodeString(strings.ReplaceAll(rest[:end], ",", "/"))
		if err != nil || len(raw)%2 != 0 {
			return name
		}
		units := make([]uint16, len(raw)/2)
		for i := range units {
			units[i] = binary.BigEndian.Uint16(raw[i*2:])
		}
		for i := 0; i < len(units); i++ {
			if units[i] >= 0xd800 && units[i] <= 0xdbff {
				if i+1 >= len(units) || units[i+1] < 0xdc00 || units[i+1] > 0xdfff {
					return name
				}
				i++
			} else if units[i] >= 0xdc00 && units[i] <= 0xdfff {
				return name
			}
		}
		out.WriteString(string(utf16.Decode(units)))
		rest = rest[end+1:]
	}
	return out.String()
}

func decodeTextCharset(raw []byte, contentType string) string {
	if len(raw) == 0 {
		return ""
	}
	if _, params, err := mime.ParseMediaType(contentType); err == nil {
		if cs := strings.TrimSpace(params["charset"]); cs != "" {
			lower := strings.ToLower(cs)
			if lower != "utf-8" && lower != "utf8" && lower != "us-ascii" && lower != "ascii" {
				if r, err := charset.NewReaderLabel(cs, bytes.NewReader(raw)); err == nil {
					if decoded, readErr := io.ReadAll(r); readErr == nil && utf8.Valid(decoded) {
						return string(decoded)
					}
				}
			}
		}
	}
	if !utf8.Valid(raw) {
		if r, err := charset.NewReaderLabel("gb18030", bytes.NewReader(raw)); err == nil {
			if decoded, readErr := io.ReadAll(r); readErr == nil && utf8.Valid(decoded) {
				return string(decoded)
			}
		}
	}
	return string(raw)
}

// MIME parse resource bounds for attacker-controlled emails (F-277a7e1152).
const (
	maxMIMEDepth         = 10
	maxMIMEAttachments   = 64
	maxMIMETextBodyBytes = 8 << 20 // total decoded text across all parts
)

// mimeParseState tracks nesting depth, attachment count, and decoded text
// volume so a hostile multipart tree cannot exhaust memory or stack.
type mimeParseState struct {
	depth       int
	attachments int
	bodyBytes   int
}

func extractBodyParts(contentType, cte string, body io.Reader, detail *MessageDetail, st *mimeParseState) {
	if st == nil {
		st = &mimeParseState{}
	}
	if st.depth >= maxMIMEDepth {
		// Drop content beyond the nesting cap instead of recursing further.
		_, _ = io.Copy(io.Discard, io.LimitReader(body, 1<<20))
		return
	}
	if contentType == "" {
		contentType = "text/plain"
	}
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		raw, _ := io.ReadAll(io.LimitReader(body, 2<<20))
		detail.TextBody = string(raw)
		return
	}
	mediaType = strings.ToLower(mediaType)
	if strings.HasPrefix(mediaType, "multipart/") {
		boundary := params["boundary"]
		if boundary == "" {
			return
		}
		st.depth++
		defer func() { st.depth-- }()
		mr := multipart.NewReader(body, boundary)
		for {
			part, err := mr.NextPart()
			if err != nil {
				break
			}
			partCT := part.Header.Get("Content-Type")
			partCTE := part.Header.Get("Content-Transfer-Encoding")
			disp := part.Header.Get("Content-Disposition")
			if part.FileName() != "" || strings.HasPrefix(strings.ToLower(disp), "attachment") {
				if st.attachments >= maxMIMEAttachments {
					_, _ = io.Copy(io.Discard, io.LimitReader(part, 1<<20))
					continue
				}
				st.attachments++
				data, _ := io.ReadAll(io.LimitReader(part, 10<<20))
				detail.HasAttachments = true
				detail.Attachments = append(detail.Attachments, AttachmentMeta{
					PartID:      fmt.Sprintf("att-%d", len(detail.Attachments)+1),
					Filename:    decodeMIMEWord(part.FileName()),
					ContentType: partCT,
					SizeBytes:   int64(len(data)),
					ContentID:   strings.Trim(part.Header.Get("Content-ID"), "<>"),
					Inline:      strings.HasPrefix(strings.ToLower(disp), "inline"),
				})
				continue
			}
			extractBodyParts(partCT, partCTE, part, detail, st)
		}
		return
	}

	decoded := decodeTransferBody(cte, body)
	// Total decoded text is bounded across the whole message.
	if st.bodyBytes+len(decoded) > maxMIMETextBodyBytes {
		if st.bodyBytes < maxMIMETextBodyBytes {
			decoded = decoded[:maxMIMETextBodyBytes-st.bodyBytes]
		} else {
			decoded = nil
		}
	}
	st.bodyBytes += len(decoded)
	switch mediaType {
	case "text/plain":
		if detail.TextBody == "" {
			detail.TextBody = decodeTextCharset(decoded, contentType)
		}
	case "text/html":
		if detail.HTMLBody == "" {
			detail.HTMLBody = decodeTextCharset(decoded, contentType)
		}
	}
}

func decodeTransferBody(cte string, r io.Reader) []byte {
	switch strings.ToLower(strings.TrimSpace(cte)) {
	case "base64":
		raw, _ := io.ReadAll(io.LimitReader(r, 36<<20))
		cleaned := strings.Map(func(c rune) rune {
			if c == '\r' || c == '\n' || c == ' ' || c == '\t' {
				return -1
			}
			return c
		}, string(raw))
		if b, err := base64.StdEncoding.DecodeString(cleaned); err == nil {
			return b
		}
		return raw
	case "quoted-printable":
		b, err := io.ReadAll(io.LimitReader(quotedprintable.NewReader(r), MaxAttachmentBytes+1))
		if err == nil {
			return b
		}
	}
	b, _ := io.ReadAll(io.LimitReader(r, MaxAttachmentBytes+1))
	return b
}

var errAttachmentTooLarge = fmt.Errorf("attachment exceeds %d bytes limit", MaxAttachmentBytes)
var errAttachmentNotFound = fmt.Errorf("attachment not found")

func extractAttachmentFromRFC2822(raw []byte, partID string) (*AttachmentDownload, error) {
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	attIdx := 0
	found, err := findAttachmentPart(msg.Header.Get("Content-Type"), msg.Body, partID, &attIdx, 0)
	if err != nil {
		return nil, err
	}
	if found == nil {
		return nil, errAttachmentNotFound
	}
	return found, nil
}

func findAttachmentPart(contentType string, body io.Reader, targetPartID string, attIdx *int, depth int) (*AttachmentDownload, error) {
	if depth >= maxMIMEDepth {
		return nil, nil
	}
	if contentType == "" {
		return nil, nil
	}
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil || !strings.HasPrefix(strings.ToLower(mediaType), "multipart/") {
		return nil, nil
	}
	boundary := params["boundary"]
	if boundary == "" {
		return nil, nil
	}
	mr := multipart.NewReader(body, boundary)
	for {
		part, err := mr.NextPart()
		if err != nil {
			break
		}
		partCT := part.Header.Get("Content-Type")
		partCTE := part.Header.Get("Content-Transfer-Encoding")
		disp := part.Header.Get("Content-Disposition")
		if part.FileName() != "" || strings.HasPrefix(strings.ToLower(disp), "attachment") {
			*attIdx++
			curID := fmt.Sprintf("att-%d", *attIdx)
			if curID == targetPartID {
				data := decodeTransferBody(partCTE, part)
				if len(data) > MaxAttachmentBytes {
					return nil, errAttachmentTooLarge
				}
				ct := partCT
				if mt, _, err := mime.ParseMediaType(partCT); err == nil && mt != "" {
					ct = mt
				}
				if ct == "" {
					ct = "application/octet-stream"
				}
				return &AttachmentDownload{
					Filename:    decodeMIMEWord(part.FileName()),
					ContentType: ct,
					SizeBytes:   int64(len(data)),
					ContentB64:  encodeB64(data),
				}, nil
			}
			continue
		}
		if found, err := findAttachmentPart(partCT, part, targetPartID, attIdx, depth+1); err != nil || found != nil {
			return found, err
		}
	}
	return nil, nil
}
