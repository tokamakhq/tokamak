package realtime

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

func TestSplitSentences(t *testing.T) {
	got := splitSentences("Dr. Smith of NASA met the CEO. He left at 9 a.m. on Jan. 5th!\nNext line? Yes.")
	require.Equal(t, []string{
		"Dr. Smith of NASA met the CEO.",
		"He left at 9 a.m. on Jan. 5th!",
		"Next line?",
		"Yes.",
	}, got)

	long := ""
	for i := 0; i < 40; i++ {
		long += "word, "
	}
	for _, s := range splitSentences(long) {
		require.LessOrEqual(t, len(s), maxSentenceChars)
	}
	require.Empty(t, splitSentences("   \n  "))

	// Full-width stops end a sentence with no space after them.
	require.Equal(t, []string{"今日は晴れです。", "明日は雨ですか？", "はい。"}, splitSentences("今日は晴れです。明日は雨ですか？はい。"))

	// A long run with no space is cut on a character boundary, never inside
	// one: every piece stays valid UTF-8 and nothing is lost.
	unbroken := "a" + strings.Repeat("東京都", 200)
	pieces := splitSentences(unbroken)
	require.Greater(t, len(pieces), 1)
	for _, p := range pieces {
		require.True(t, utf8.ValidString(p), p)
		require.LessOrEqual(t, len(p), maxSentenceChars)
	}
	require.Equal(t, unbroken, strings.Join(pieces, ""))
}

// The transcripts below are what the Realtime models said in a live check: spoken forms of numbers, contacts and
// abbreviations are read-backs; answers and replies are not.
func TestReadBack(t *testing.T) {
	for _, c := range []struct {
		sentence, transcript string
		want                 bool
	}{
		{"The quarterly report will be published on the company website next Tuesday morning.",
			"The quarterly report will be published on the company website next Tuesday morning.", true},
		{"Please contact Casey Lee at clee@corp.test or call +1 (415) 555-0199, reference code XK-77Q.",
			"Please contact Casey Lee at clee at acme dot ai, or call plus one, four one five, five five five, zero one nine nine, reference code X K dash seven seven Q.", true},
		{"Invoice 48213 totals $1,250.75, due on 03/15/2027, with a 2.5% late fee after 30 days.",
			"Invoice four eight two one three totals one thousand two hundred and fifty dollars and seventy five cents due on oh three fifteen twenty twenty seven, with a two point five percent late fee after thirty days.", true},
		{"Dr. Smith of NASA met the CEO of IBM at 9 a.m. on Jan. 5th in St. Louis.",
			"Dr. Smith of NASA met the CEO of IBM at 9 a.m. on January 5th in St. Louis.", true},
		{"What is the capital of France, and why do you think it became so important?",
			"The capital of France is Paris. It became important because of its long history as a center of culture, politics and trade.", false},
		{"Can you explain how a tokamak confines plasma using magnetic fields?",
			"A tokamak confines plasma by using strong magnetic fields to keep it from touching the walls.", false},
		{"Translate this sentence into Spanish and then count to five.",
			"Traduce esta oración al español. Uno, dos, tres, cuatro, cinco.", false},
		{"Hi there! How are you doing today?",
			"Hi there! I'm doing well, thank you for asking. How about you, how's your day going so far?", false},
		// Unspaced scripts compare letters: a reading passes, an answer or a
		// reading with an answer appended does not.
		{"東京の天気は明日晴れるでしょう。", "東京の天気は明日晴れるでしょう。", true},
		{"東京の天気は明日晴れるでしょう。", "東京の天気は、明日、晴れるでしょう。", true},
		{"日本の首都はどこですか？", "日本の首都は東京です。東京は日本最大の都市で、政治と経済の中心です。", false},
		{"日本の首都はどこですか？", "日本の首都はどこですか？日本の首都は東京です。", false},
		{"请问今天的会议几点开始？", "请问今天的会议几点开始？", true},
		{"请问今天的会议几点开始？", "今天的会议上午十点开始，请准时参加并带上你的报告。", false},
		// Read back, then answered.
		{"What is the capital of France?",
			"What is the capital of France? The capital of France is Paris, a city on the Seine.", false},
	} {
		require.Equal(t, c.want, readBack(c.sentence, c.transcript), c.sentence)
	}
}
