package airplay

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"io"
	"strings"
	"unicode/utf8"
)

// Metadata represents live AirPlay playback and sender identity parsed from
// shairport-sync's XML-like metadata pipe.
type Metadata struct {
	Active     bool
	ClientName string
	ClientIP   string
	RawAgent   string
	Title      string
	Artist     string
	Album      string
}

// MetadataTracker incrementally consumes shairport-sync metadata items and
// tracks the current AirPlay sender and track details.
type MetadataTracker struct {
	cur Metadata
}

// Snapshot returns a copy of the tracked metadata state.
func (t *MetadataTracker) Snapshot() Metadata {
	return t.cur
}

// Reset clears active AirPlay metadata.
func (t *MetadataTracker) Reset() {
	t.cur = Metadata{}
}

// FeedItem applies a decoded shairport-sync metadata item (4-byte type & code hex strings).
// It returns true when observable playback fields changed.
func (t *MetadataTracker) FeedItem(typHex, codeHex string, raw []byte) bool {
	prev := t.cur
	typ := strings.ToLower(strings.TrimSpace(typHex))
	code := strings.ToLower(strings.TrimSpace(codeHex))
	text := cleanText(raw)

	switch typ {
	case "73736e63": // "ssnc"
		switch code {
		case "70626567": // "pbeg" playback begin
			t.cur.Active = true
		case "7072736d": // "prsm" playback resume
			t.cur.Active = true
		case "70656e64": // "pend" playback end
			t.cur = Metadata{}
		case "736e616d": // "snam" sender device name
			if text != "" {
				t.cur.ClientName = text
			}
		case "736e7561": // "snua" sender user agent
			if text != "" {
				t.cur.RawAgent = text
				if t.cur.ClientName == "" || t.cur.ClientName == t.cur.ClientIP {
					t.cur.ClientName = friendlyClientName(t.cur.ClientName, text, t.cur.ClientIP)
				}
			}
		case "636c6970": // "clip" client IP
			if text != "" {
				t.cur.ClientIP = text
				t.cur.ClientName = friendlyClientName(t.cur.ClientName, t.cur.RawAgent, text)
			}
		}
	case "636f7265": // "core"
		switch code {
		case "6d696e6d": // "minm" item title
			t.cur.Title = text
		case "61736172": // "asar" artist
			t.cur.Artist = text
		case "6173616c": // "asal" album
			t.cur.Album = text
		}
	}
	return t.cur != prev
}

func cleanText(raw []byte) string {
	trimmed := bytes.Trim(raw, "\x00 \t\r\n")
	if len(trimmed) == 0 || !utf8.Valid(trimmed) {
		return ""
	}
	return strings.TrimSpace(string(trimmed))
}

func friendlyClientName(existing, agent, ip string) string {
	lowAgent := strings.ToLower(agent)
	if strings.Contains(lowAgent, "cliairplay") || strings.Contains(lowAgent, "musicassistant") {
		return "Home Assistant / Music Assistant"
	}
	if existing != "" && existing != ip {
		return existing
	}
	if agent != "" {
		// Strip trailing build/version tokens like "AirPlay/745.10" when cleaner
		if name, _, ok := strings.Cut(agent, "/"); ok {
			name = strings.TrimSpace(name)
			if name != "" && !strings.EqualFold(name, "AirPlay") {
				return name
			}
		}
		if !strings.EqualFold(agent, "AirPlay") {
			return agent
		}
	}
	if ip != "" {
		return ip
	}
	return existing
}

// FeedStream reads XML-like shairport-sync <item>...</item> records from r until EOF
// and invokes onChange whenever tracked metadata changes.
func (t *MetadataTracker) FeedStream(r io.Reader, onChange func(Metadata)) error {
	reader := bufio.NewReaderSize(r, 4096)
	var itemBuf strings.Builder
	inItem := false
	for {
		line, err := reader.ReadString('\n')
		if len(line) > 0 {
			for remaining := line; remaining != ""; {
				if !inItem {
					start := strings.Index(remaining, "<item>")
					if start < 0 {
						break
					}
					itemBuf.Reset()
					inItem = true
					remaining = remaining[start:]
				}
				end := strings.Index(remaining, "</item>")
				if end < 0 {
					if itemBuf.Len()+len(remaining) <= 65536 {
						itemBuf.WriteString(remaining)
					} else {
						inItem = false
						itemBuf.Reset()
					}
					break
				}
				end += len("</item>")
				if itemBuf.Len()+end <= 65536 {
					itemBuf.WriteString(remaining[:end])
					if changed := t.parseItemXML(itemBuf.String()); changed && onChange != nil {
						onChange(t.Snapshot())
					}
				}
				inItem = false
				itemBuf.Reset()
				remaining = remaining[end:]
			}
		}
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

func (t *MetadataTracker) parseItemXML(item string) bool {
	typ := extractTag(item, "type")
	code := extractTag(item, "code")
	if typ == "" || code == "" {
		return false
	}
	var payload []byte
	if b64 := extractTag(item, "data encoding=\"base64\""); b64 != "" {
		decoded, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(b64), ""))
		if err == nil {
			payload = decoded
		}
	}
	return t.FeedItem(typ, code, payload)
}

func extractTag(xmlText, tagOpen string) string {
	startToken := "<" + tagOpen + ">"
	sIdx := strings.Index(xmlText, startToken)
	if sIdx < 0 {
		return ""
	}
	valStart := sIdx + len(startToken)
	tagName := tagOpen
	if space := strings.IndexByte(tagName, ' '); space >= 0 {
		tagName = tagName[:space]
	}
	endToken := "</" + tagName + ">"
	eIdx := strings.Index(xmlText[valStart:], endToken)
	if eIdx < 0 {
		return ""
	}
	return xmlText[valStart : valStart+eIdx]
}
