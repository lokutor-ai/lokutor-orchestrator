package orchestrator

import (
	"context"
	"strings"
	"testing"
	"time"
)

// A piece of the model's stream that ends a sentence, starts the next and ends in a space ("… sigo. ¿Me "), followed
// by a piece that starts with the next word ("oye bien?"): the space between the two words is theirs. It was trimmed
// with what was left after the sentence was handed to the voice, so the voice was given "¿Meoye bien?" while the
// conversation kept "¿Me oye bien?". In production 2 of 217 replies of 2026-12-21..23 reached the voice one character
// shorter than the reply that was recorded.
func TestSpaceBetweenWordsSplitAcrossStreamPiecesIsKept(t *testing.T) {
	cases := []struct {
		chunks []string
		want   string
	}{
		{[]string{"Sí, aquí sigo. ¿Me ", "oye bien?"}, "¿Me oye bien?"},
		{[]string{"Vale, Sandra, no pasa nada. Le ", "volvemos a llamar en otro momento."}, "Le volvemos a llamar en otro momento."},
		{[]string{"Oiga, ¿sigue ahí? Si\n", "le viene mal ahora, le llamo en otro momento."}, "Si le viene mal ahora, le llamo en otro momento."},
		// As before: the space that follows the sentence is not the next one's.
		{[]string{"Sí, aquí sigo. ", "¿Me oye bien?"}, "¿Me oye bien?"},
		{[]string{"Sí, aquí sigo.", " ¿Me", " oye bien?"}, "¿Me oye bien?"},
	}
	for _, c := range cases {
		llm := &chunkedLLM{script: [][]string{c.chunks}}
		tts := &countingTTS{}
		orch := NewWithAllLayers(&MockSTTProvider{transcribeResult: "x"}, llm, tts, nil, DefaultConfig(), &NoOpLogger{})
		session := NewConversationSession("stream-space")
		ms := orch.NewManagedStream(context.Background(), session)
		ms.runLLMAndTTS(context.Background(), "hola")
		deadline := time.Now().Add(3 * time.Second)
		var voiced string
		for {
			tts.mu.Lock()
			voiced = strings.Join(strings.Fields(strings.Join(tts.said, " ")), " ")
			tts.mu.Unlock()
			if strings.Contains(voiced, c.want) || time.Now().After(deadline) {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !strings.Contains(voiced, c.want) {
			t.Errorf("%q: the voice was handed %q, want it to contain %q", c.chunks, voiced, c.want)
		}
		whole := strings.Join(strings.Fields(strings.Join(c.chunks, "")), " ")
		if voiced != whole {
			t.Errorf("%q: the voice was handed %q, the model wrote %q", c.chunks, voiced, whole)
		}
		ms.Close()
	}
}
