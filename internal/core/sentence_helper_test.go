package core

// sentence is MailSentence's text, fitting or not.
func sentence(count int, senders []Sender, cmd string) string {
	s, _ := MailSentence(count, senders, cmd)
	return s
}
