package extapp

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"strings"
	"time"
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

func parseAddressList(raw string) []Address {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	list, err := mail.ParseAddressList(raw)
	if err != nil {
		if a, err2 := mail.ParseAddress(raw); err2 == nil {
			return []Address{{Name: a.Name, Email: a.Address}}
		}
		return []Address{{Email: raw}}
	}
	out := make([]Address, 0, len(list))
	for _, a := range list {
		out = append(out, Address{Name: a.Name, Email: a.Address})
	}
	return out
}

func buildRFC2822Message(from string, req SendMessageRequest) []byte {
	var b strings.Builder
	b.WriteString("From: " + sanitizeHeaderValue(from) + "\r\n")
	if len(req.To) > 0 {
		b.WriteString("To: " + sanitizeHeaderValue(strings.Join(req.To, ", ")) + "\r\n")
	}
	if len(req.Cc) > 0 {
		b.WriteString("Cc: " + sanitizeHeaderValue(strings.Join(req.Cc, ", ")) + "\r\n")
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

	mixedBoundary := "urmail_ext_mixed_boundary"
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
		b.WriteString(strings.TrimSpace(att.ContentB64) + "\r\n")
	}
	b.WriteString("--" + mixedBoundary + "--\r\n")
	return []byte(b.String())
}

func writeRFC2822Body(b *strings.Builder, textBody, htmlBody string) {
	if htmlBody != "" && textBody != "" {
		boundary := "urmail_ext_alt_boundary"
		b.WriteString("Content-Type: multipart/alternative; boundary=\"" + boundary + "\"\r\n\r\n")
		b.WriteString("--" + boundary + "\r\n")
		b.WriteString("Content-Type: text/plain; charset=UTF-8\r\nContent-Transfer-Encoding: base64\r\n\r\n")
		b.WriteString(base64.StdEncoding.EncodeToString([]byte(textBody)) + "\r\n")
		b.WriteString("--" + boundary + "\r\n")
		b.WriteString("Content-Type: text/html; charset=UTF-8\r\nContent-Transfer-Encoding: base64\r\n\r\n")
		b.WriteString(base64.StdEncoding.EncodeToString([]byte(htmlBody)) + "\r\n")
		b.WriteString("--" + boundary + "--\r\n")
	} else if htmlBody != "" {
		b.WriteString("Content-Type: text/html; charset=UTF-8\r\nContent-Transfer-Encoding: base64\r\n\r\n")
		b.WriteString(base64.StdEncoding.EncodeToString([]byte(htmlBody)) + "\r\n")
	} else {
		b.WriteString("Content-Type: text/plain; charset=UTF-8\r\nContent-Transfer-Encoding: base64\r\n\r\n")
		b.WriteString(base64.StdEncoding.EncodeToString([]byte(textBody)) + "\r\n")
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
	if detail.Subject == "" {
		detail.Subject = decodeMIMEWord(hdr.Get("Subject"))
	}
	if len(detail.From) == 0 {
		detail.From = parseAddressList(hdr.Get("From"))
	}
	if len(detail.To) == 0 {
		detail.To = parseAddressList(hdr.Get("To"))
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
	extractBodyParts(ct, cte, msg.Body, &detail)
	return detail
}

func decodeMIMEWord(s string) string {
	dec := new(mime.WordDecoder)
	out, err := dec.DecodeHeader(s)
	if err != nil {
		return s
	}
	return out
}

func extractBodyParts(contentType, cte string, body io.Reader, detail *MessageDetail) {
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
				data, _ := io.ReadAll(io.LimitReader(part, 10<<20))
				detail.HasAttachments = true
				detail.Attachments = append(detail.Attachments, AttachmentMeta{
					PartID:      fmt.Sprintf("att-%d", len(detail.Attachments)+1),
					Filename:    part.FileName(),
					ContentType: partCT,
					SizeBytes:   int64(len(data)),
					ContentID:   strings.Trim(part.Header.Get("Content-ID"), "<>"),
					Inline:      strings.HasPrefix(strings.ToLower(disp), "inline"),
				})
				continue
			}
			extractBodyParts(partCT, partCTE, part, detail)
		}
		return
	}

	decoded := decodeTransferBody(cte, body)
	switch mediaType {
	case "text/plain":
		if detail.TextBody == "" {
			detail.TextBody = string(decoded)
		}
	case "text/html":
		if detail.HTMLBody == "" {
			detail.HTMLBody = string(decoded)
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
	found, err := findAttachmentPart(msg.Header.Get("Content-Type"), msg.Body, partID, &attIdx)
	if err != nil {
		return nil, err
	}
	if found == nil {
		return nil, errAttachmentNotFound
	}
	return found, nil
}

func findAttachmentPart(contentType string, body io.Reader, targetPartID string, attIdx *int) (*AttachmentDownload, error) {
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
					Filename:    part.FileName(),
					ContentType: ct,
					SizeBytes:   int64(len(data)),
					ContentB64:  encodeB64(data),
				}, nil
			}
			continue
		}
		if found, err := findAttachmentPart(partCT, part, targetPartID, attIdx); err != nil || found != nil {
			return found, err
		}
	}
	return nil, nil
}
