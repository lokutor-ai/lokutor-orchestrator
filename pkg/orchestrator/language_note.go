package orchestrator

// The pinned-language note (Config.PinnedLanguageNote, 2026-12-18).
//
// An agent pinned to one language, with a caller who speaks another, sometimes wrote its decision as the reply, and on a
// call every written word is spoken: "The caller speaks Spanish, but this line is in English, so I reply in English."
// then a blank line and the real answer. Claude Haiku (thinking off) did it when the agent's own prompt asked for the
// caller's language ("If the caller speaks Spanish, answer in Spanish"), in 23 of 36 simulated calls, nearly always in
// its first reply; the speaking rules' line that every written word is said did not stop it, and neither did
// rewording the language section (22/36) nor restating it at the end of the system prompt (23/36). This note after the
// caller's words took it to 10 of 36 and the replies in the pinned language from 51% to 86% of lines; framed as coming
// from the line rather than the caller it held the language more (91%) and leaked more (16/36). Thinking (effort low)
// leaked 0/36 but followed the agent's prompt rather than the pinned language (45%) and costs time on every turn.
// lokutor_tts finance/measurements/language_leak_2026-12-18.
//
// It goes at the end of the request, after the cached prompt and history, and is never kept in the history: about 15
// tokens a request. The same note goes on every request that may become the reply (the turn's, a tool round's, a
// speculative one), so a speculative reply taken over is asked as the turn would have been.

// pinnedLanguageNote is the note for a call in langName.
func pinnedLanguageNote(langName string) string {
	return "(Reply in " + langName + ", with only the words the caller hears.)"
}

// ReplyNotes is what goes after the conversation in a request for the agent's reply: the pinned-language note when the
// session has it (Config.PinnedLanguageNote) and its language is pinned, the caller's-language note when the session has a
// list of languages (SetCallerLanguages), else nothing.
func (s *ConversationSession) ReplyNotes() []Message {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	on, lang, names, heard := s.languageNote, s.CurrentLanguage, s.callerLanguages, s.heardLanguage
	s.mu.RUnlock()
	if len(names) > 1 && !languageIsPinned(lang) { // caller_languages.go
		now := ""
		if heard != nil {
			if l := heard(); languageIsPinned(l) {
				now = languageCodeToName(l)
			}
		}
		return []Message{{Role: "user", Content: callerLanguageNote(names, now)}}
	}
	if !on || !languageIsPinned(lang) {
		return nil
	}
	return []Message{{Role: "user", Content: pinnedLanguageNote(languageCodeToName(lang))}}
}

// withReplyNotes is msgs with the session's reply notes after them.
func withReplyNotes(msgs []Message, s *ConversationSession) []Message {
	if notes := s.ReplyNotes(); len(notes) > 0 {
		return append(append([]Message(nil), msgs...), notes...)
	}
	return msgs
}
