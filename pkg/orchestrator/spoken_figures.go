package orchestrator

import "strings"

// Dictated numbers as figures (Config.DictatedFigures, 2026-12-22).
//
// Every "# How you speak" says "Numbers, dates and times as words, never digits", so a phone number a caller dictates
// stays number words everywhere in the call: in the caller's recognised turns ("seis tres tres, catro cero", then "oito
// un, dous sete") and in the agent's own read-back. The first time it exists as digits is inside the tool call, and with
// thinking off the talker (Claude Haiku 5.5) writes that compact string wrong: on 66 simulated calls of 2026-12-22 the
// booked phone was right in 29 of 48, in 2 of 18 Catalan, Basque and Galician bookings, after a correct read-back
// (lokutor_tts .scratch-start/agent_level_1222/talker_deepseek). Replayed as plain requests, one Galician history gave
// the same wrong number 12 times of 12. The same history with the agent's read-back written "6 3 3 4 0 8 1 2 7" gave the
// right one 24 of 24 (22 of 24 with commas between the groups), and 6 of 6 with the whole number said in one caller
// turn. Without the words-only rule the model reads back in figures by itself and the argument is right. What did not
// work: telling it to "write the digits one by one in the tool" (1 of 8); a field in the tool to spell the number in
// first (it asked the caller again, or said the field's instruction aloud); the caller's turns alone in figures (3 of
// 6: the agent's own read-backs in words still misled it). Written one figure at a time the model is exact, each word
// being one figure, and the argument is then a copy of what the caller heard.
//
// So the rule gets one exception: a number said digit by digit is written in figures, each on its own, in one run, and
// said back whole. The voice reads "6 3 3 4 0" as "seis tres tres cuatro cero" (the synthesis server expands figures
// in the sentence's language), so the caller hears the words as before; the transcript and the model's history hold the
// figures. With it, the same 11 scenarios six times each: phone right 43 of 47 (Spanish 24 of 24, Catalan 6 of 6,
// Galician 6 of 6, English 5 of 5), final booking fully right 44 of 54 (32 before). Basque stayed at 2 of 6: the model
// reads "zortzi bat" (eight one) as eight, says the eight digits back, and books what it said. About 0.6 more agent
// turns a call (the read-back).
//
// Slower (2026-12-31, Dani: a number being written down has to come slowly, in the voice's own way, not stretched audio):
// the live voice pk5 says "9 1 0. 7 8 2. 8 9 9." 1.17x as long as the run and "9, 1, 0, 7…" 1.34x (12 takes a form, 3
// voices). Without the sentence the model answers "más despacio" with nine paragraphs, dots or words. Off: every section byte for byte as before.
const (
	numbersRule = "- Numbers, dates and times as words, never digits."
	figuresRule = " The one exception is a number said digit by digit (a phone, an account or reference number, a code):" +
		" that one is always figures, never words. Every time you say one, theirs or yours, write one figure at a time with" +
		" a space between them and nothing else, as in 6 1 2 3 4 5. Your voice reads each figure out. When they dictate" +
		" one, say all of it back once you have it, before you use it. When they are writing yours down or ask for it" +
		" slower, a full stop after every two or three figures slows your voice, as in 6 1 2. 3 4 5. and if that is still too" +
		" fast for them, a comma after every figure, as in 6, 1, 2, 3, 4, 5. Never mention how you write it."
)

// rulesFigures is the bit of a session's speakingRules that adds figuresRule to its section.
const rulesFigures speakingRules = 1 << 7

// withDictatedFigures is a rendered system prompt with the exception after its section's numbers rule (the section
// comes before the agent's own text, so the first such line is the platform's).
func withDictatedFigures(prompt string) string {
	return strings.Replace(prompt, numbersRule, numbersRule+figuresRule, 1)
}
