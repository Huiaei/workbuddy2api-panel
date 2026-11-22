package server

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
)

// TestSpeechRetriesNextAccountOnTruncatedStream（来源：报告者 fork c405254，issue #277）
// 第一个号的 SSE 在 delta 中途被切断（没有 speech.audio.done），第二个号正常：
// 客户端应拿到这一整段音频，而不是半段。
//
// 修复前 Speech 把「EOF 没有 done」当成功，第一段半音频就直接 200 出去了，
// 第二个号根本不会被选中——线上症状是「200 + 132480 字节的半段音频」。
func TestSpeechRetriesNextAccountOnTruncatedStream(t *testing.T) {
	pcm := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	truncated := fmt.Sprintf("data: {\"type\":\"speech.audio.delta\",\"audio\":{\"data\":%q}}\n",
		base64.StdEncoding.EncodeToString(pcm[:4]))

	var seen []string
	handle := func(r *http.Request) (*http.Response, error) {
		seen = append(seen, r.Header.Get("Authorization"))
		if len(seen) == 1 {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(truncated)),
			}, nil
		}
		return speechSSEResponse(pcm[:4], pcm[4:]), nil
	}
	h := NewHandler(Config{
		Pool: testPoolWith(
			&auth.Auth{UID: "c1", AccessToken: "at-1", ExpiresAt: 9999999999, Domain: "www.codebuddy.cn"},
			&auth.Auth{UID: "c2", AccessToken: "at-2", ExpiresAt: 9999999999, Domain: "www.codebuddy.cn"},
		),
		Upstream:   audioTestUpstream(handle),
		TTSEnabled: true,
	})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/audio/speech",
		strings.NewReader(`{"model":"tts-1","input":"你好","response_format":"pcm"}`)))

	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s（换号后应拿到完整音频）", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(rec.Body.Bytes(), pcm) {
		t.Fatalf("PCM=%v want %v（不能把第一段的半截音频回给客户端）", rec.Body.Bytes(), pcm)
	}
	if len(seen) != 2 || seen[0] == seen[1] {
		t.Fatalf("应换到第二个号重试一次，实际调用了 %d 次: %v", len(seen), seen)
	}
}
