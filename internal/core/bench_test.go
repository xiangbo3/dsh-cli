// Built with AI-assisted development (Deepseek Harness)
// Copyright (C) 2026 xiangbo3

package core

import (
	"testing"

	"dsh-cli/internal/protocol"
)

func BenchmarkTranscriptApply(b *testing.B) {
	tr := NewTranscript()
	seq := int64(0)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		seq++
		tr.Apply(&protocol.SessionEvent{Type: "turn/start", Seq: seq, Time: seq * 1000, Data: []byte(`{"turn":1}`)})
		seq++
		tr.Apply(&protocol.SessionEvent{Type: "user/message", Seq: seq, Time: seq * 1000, Data: []byte(`{"id":"m1","role":"user","content":[{"type":"text","text":"hello"}],"source":{"kind":"user"}}`)})
	}
}

func BenchmarkStoreEvent(b *testing.B) {
	s := NewStore("http://127.0.0.1:3080")
	seq := int64(0)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		seq++
		s.Event("s1", &protocol.SessionEvent{Type: "turn/start", Seq: seq, Time: seq * 1000, Data: []byte(`{"turn":1}`)})
		seq++
		s.Event("s1", &protocol.SessionEvent{Type: "user/message", Seq: seq, Time: seq * 1000, Data: []byte(`{"id":"m1","role":"user","content":[{"type":"text","text":"hello"}],"source":{"kind":"user"}}`)})
	}
}

// BenchmarkStoreChunkEvent is the pump's old cost per streaming chunk: a
// full Store.Event with the assistant/chunk payload decoded inside.
func BenchmarkStoreChunkEvent(b *testing.B) {
	s := NewStore("http://127.0.0.1:3080")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.Event("s1", &protocol.SessionEvent{Type: "assistant/chunk", Seq: 0, Time: int64(i) * 10, Data: []byte(`{"turn":1,"step":1,"chunk":{"type":"text-delta","index":0,"text":"x"}}`)})
	}
}

// BenchmarkStoreChunk is the new hot path: the fold takes the pre-decoded
// chunk straight.
func BenchmarkStoreChunk(b *testing.B) {
	s := NewStore("http://127.0.0.1:3080")
	c := &protocol.StreamChunk{Type: "text-delta", Index: 0, Text: "x"}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.Chunk("s1", 1, 1, int64(i)*10, c)
	}
}
