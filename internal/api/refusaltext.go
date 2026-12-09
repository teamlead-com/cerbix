package api

import (
	"errors"
	"strings"
)

// refusalText is the answer to a typed refusal (iter-0232 item 19, D-0297): the sentence of the first
// of sentinels that err is, without the "store: " every store error starts with, followed by the
// detail its maker attached right after it (fmt.Errorf("%w: detail", sentinel)) — and nothing of a
// layer wrapped around it, whose text is the server's. A body is a fixed sentence, never the chain's
// text. err must be one of sentinels (errors.Is); a caller asks only after it matched.
//
// The detail is the refusal's own: every site that wraps one of the refusals answered this way
// attaches values it composed itself (an id, a count, a slug, a time), never another error's text.
func refusalText(err error, sentinels ...error) string {
	for _, sentinel := range sentinels {
		if !errors.Is(err, sentinel) {
			continue
		}
		s := sentinel.Error()
		text := err.Error()
		detail := ""
		if i := strings.Index(text, s); i >= 0 {
			detail = text[i+len(s):]
		}
		return strings.TrimPrefix(s, "store: ") + detail
	}
	return "invalid request"
}
