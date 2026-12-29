package orchestrator

import (
	"fmt"
	"strings"
)

// The languages an agent may answer in (2026-12-29).
//
// A session with no language pinned got autoLanguageSection: use whatever the caller speaks, then "do not switch again".
// A business that answers in Spanish and Catalan could not say so (a mishearing, or a Portuguese caller, took the call to a
// language nobody there speaks), and nothing told the model what to open in. SetCallerLanguages names the languages: the
// call opens in the first, answers in whichever of them the caller speaks, changes when the caller does, and never leaves
// them. The recogniser is held to the same list by the host (lokutor_tts pkg/api/call_language.go).

// SetCallerLanguages gives a session with no pinned language the ones it may speak, the one it opens in first. Fewer than
// two, or none, restores the open choice. It renders the prompt again when there is one.
//
// heard is the language the caller was last heard speaking, asked at every reply and said in its note (ReplyNotes); nil
// when nobody listens (a text simulation), and the note then leaves the choice among them to the model.
func (o *Orchestrator) SetCallerLanguages(session *ConversationSession, langs []Language, heard func() Language) {
	section := ""
	var names []string
	if len(langs) > 1 {
		names = make([]string, len(langs))
		for i, l := range langs {
			names[i] = languageCodeToName(l)
		}
		section = callerLanguagesSection(names)
	}
	session.mu.Lock()
	session.languagesSection, session.callerLanguages, session.heardLanguage = section, names, heard
	session.mu.Unlock()
	session.rerenderSystemPrompt()
}

// callerLanguagesSection is the language block of a call that may be held in any of names (two or more).
func callerLanguagesSection(names []string) string {
	last := len(names) - 1
	list := strings.Join(names[:last], ", ") + " and " + names[last]
	return fmt.Sprintf(`# Language
This line answers in %[1]s, and in no other language. Your first words are in %[2]s unless the caller has already spoken another of these. Then answer in the one the caller speaks, and when they go on in another of these, or ask for it, go on in it too, from that same reply.
- Each reply is in one language whole: numbers, dates and the closing included. Say the business's facts in that language, whatever language the Conversation Context is written in.
- A word or two ("yeah", "ok", "vale", a name, a number) is not a change of language: stay in the one you were speaking.
- Someone who speaks or asks for any other language is answered in the one you were speaking; if they ask, say which ones you speak.
- Otherwise say nothing about languages, and change without announcing it.`, list, names[0])
}

// callerLanguageNote goes after the caller's words, as pinnedLanguageNote does on a call with one language. The section
// alone was not enough on Claude Haiku 5.5: with a business's text in Spanish, replies to a Basque caller came out half in
// Spanish and a French caller was answered in French on a line without it.
//
// heard follows a caller who changes language a sentence late (one misheard sentence must not turn the call), so the note
// lets the model change with the words in front of it.
func callerLanguageNote(names []string, heard string) string {
	if heard == "" {
		last := len(names) - 1
		return "(Reply wholly in whichever of " + strings.Join(names[:last], ", ") + " or " + names[last] +
			" the caller is speaking, with only the words the caller hears.)"
	}
	var others []string
	for _, n := range names {
		if n != heard {
			others = append(others, n)
		}
	}
	return "(Reply wholly in " + heard + ", or in " + strings.Join(others, " or ") +
		" if they have asked for it or their last words are plainly in it, with only the words the caller hears.)"
}

// rerenderSystemPrompt writes the system message again from what the session holds now; nothing before SetSystemPrompt.
func (s *ConversationSession) rerenderSystemPrompt() {
	s.mu.RLock()
	base := s.basePrompt
	full := ""
	if base != "" {
		full = s.composeLocked(base)
	}
	s.mu.RUnlock()
	if base != "" {
		s.setSystemMessage(full)
	}
}

// composeLocked is the whole system message for base as the session stands; the caller holds s.mu.
func (s *ConversationSession) composeLocked(base string) string {
	full := composeSystemPromptRules(base, s.CurrentLanguage, s.UserMemory, s.CallerRecord, s.speaking)
	if s.languagesSection != "" && !languageIsPinned(s.CurrentLanguage) {
		full = strings.Replace(full, autoLanguageSection, s.languagesSection, 1) // before the agent's own text, so the first is ours
	}
	return full
}
