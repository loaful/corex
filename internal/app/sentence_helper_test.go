package app

import "github.com/loaful/corex/internal/core"

// sentence is core.MailSentence's text, fitting or not.
func sentence(count int, senders []core.Sender, cmd string) string {
	s, _ := core.MailSentence(count, senders, cmd)
	return s
}
