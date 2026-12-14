package gen

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMPSizeFor(t *testing.T) {
	cases := []struct {
		aspect string
		mp     float64
		want   string
	}{
		{"1:1", 1.0, "1024x1024"},
		{"16:9", 1.0, "1376x768"},
		{"21:9", 1.0, "1568x672"},
		// MiniMax-H3-Image 16MP 권장 크기 표와 일치
		{"1:1", 16.0, "4096x4096"},
		{"16:9", 16.0, "5472x3072"},
		{"21:9", 16.0, "6272x2688"},
		{"4:3", 16.0, "4736x3552"},
	}
	for _, c := range cases {
		if got := mpSizeFor(c.aspect, c.mp); got != c.want {
			t.Fatalf("[%s mp=%g] 크기 오류: got %s want %s", c.aspect, c.mp, got, c.want)
		}
	}
}

func TestValidSize(t *testing.T) {
	for _, s := range []string{"4096x4096", "2048x2048", "6272x2688"} {
		if !ValidSize(s) {
			t.Fatalf("%q는 유효한 크기여야 합니다", s)
		}
	}
	for _, s := range []string{"", "4096", "4096X4096", "0x100", "100x-1", "axb"} {
		if ValidSize(s) {
			t.Fatalf("%q는 유효하지 않은 크기여야 합니다", s)
		}
	}
}

func TestLocalFixedSizeMode(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &gotBody)
		resp := map[string]any{"data": []map[string]any{{"b64_json": base64.StdEncoding.EncodeToString([]byte("ok"))}}}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	c := NewLocal("", "", srv.URL, 16.0, 6, "fixed", "4096x4096")
	// 종횡비와 무관하게 고정 크기를 요청해야 합니다
	if _, err := c.GenerateImage(context.Background(), "strip", nil, "21:9"); err != nil {
		t.Fatalf("생성 실패: %v", err)
	}
	if gotBody["size"] != "4096x4096" {
		t.Fatalf("고정 size 미적용: %v", gotBody["size"])
	}
	if gotBody["num_inference_steps"] != float64(6) {
		t.Fatalf("steps 오류: %v", gotBody["num_inference_steps"])
	}

	// 무효한 고정 크기는 메가픽셀 계산으로 폴백합니다
	c2 := NewLocal("", "", srv.URL, 1.0, 25, "fixed", "not-a-size")
	if _, err := c2.GenerateImage(context.Background(), "strip", nil, "21:9"); err != nil {
		t.Fatalf("폴백 생성 실패: %v", err)
	}
	if gotBody["size"] != "1568x672" {
		t.Fatalf("무효 고정 크기 폴백 오류: %v", gotBody["size"])
	}
}

func TestLocalGenerationRequest(t *testing.T) {
	var gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &gotBody)
		payload := []byte("png-bytes")
		resp := map[string]any{"data": []map[string]any{{"b64_json": base64.StdEncoding.EncodeToString(payload)}}}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	c := NewLocal("", "Qwen/Qwen-Image-2.1", srv.URL, 1.0, 25, "aspect", "")
	got, err := c.GenerateImage(context.Background(), "test prompt", nil, "21:9")
	if err != nil {
		t.Fatalf("생성 실패: %v", err)
	}
	if string(got) != "png-bytes" {
		t.Fatalf("이미지 불일치: %q", got)
	}
	if gotPath != "/v1/images/generations" {
		t.Fatalf("경로 오류: %s", gotPath)
	}
	if gotBody["size"] != "1568x672" {
		t.Fatalf("size 오류: %v", gotBody["size"])
	}
	if gotBody["response_format"] != "b64_json" {
		t.Fatalf("response_format 오류: %v", gotBody["response_format"])
	}
	if _, ok := gotBody["quality"]; ok {
		t.Fatal("호환 모드에서는 quality가 포함되면 안 됩니다")
	}
	if _, ok := gotBody["output_format"]; ok {
		t.Fatal("호환 모드에서는 output_format이 포함되면 안 됩니다")
	}
	if gotBody["num_inference_steps"] != float64(25) {
		t.Fatalf("steps 오류: %v", gotBody["num_inference_steps"])
	}
	if gotBody["guidance_scale"] != 1.0 {
		t.Fatalf("guidance 오류: %v", gotBody["guidance_scale"])
	}
	if gotBody["model"] != "Qwen/Qwen-Image-2.1" {
		t.Fatalf("model 오류: %v", gotBody["model"])
	}
}

func TestLocalEditUsesImageField(t *testing.T) {
	var contentType string
	var fieldNames []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contentType = r.Header.Get("Content-Type")
		_ = r.ParseMultipartForm(8 << 20)
		for name := range r.MultipartForm.File {
			fieldNames = append(fieldNames, name)
		}
		resp := map[string]any{"data": []map[string]any{{"b64_json": base64.StdEncoding.EncodeToString([]byte("ok"))}}}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	c := NewLocal("", "", srv.URL, 1.0, 25, "aspect", "")
	_, err := c.GenerateImage(context.Background(), "edit", [][]byte{[]byte("img1"), []byte("img2")}, "16:9")
	if err != nil {
		t.Fatalf("편집 실패: %v", err)
	}
	if !strings.HasPrefix(contentType, "multipart/form-data") {
		t.Fatalf("content-type 오류: %s", contentType)
	}
	found := false
	for _, n := range fieldNames {
		if n == "image[]" {
			t.Fatal("호환 모드에서는 image[]가 아니라 image 필드여야 합니다")
		}
		if n == "image" {
			found = true
		}
	}
	if !found {
		t.Fatalf("image 필드 누락: %v", fieldNames)
	}
}

func TestLocalDetailError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"detail":"Invalid size format: 'x'."}`))
	}))
	defer srv.Close()

	c := NewLocal("", "", srv.URL, 1.0, 25, "aspect", "")
	_, err := c.GenerateImage(context.Background(), "x", nil, "1:1")
	if err == nil || !strings.Contains(err.Error(), "Invalid size format") {
		t.Fatalf("FastAPI detail 오류가 반영되지 않았습니다: %v", err)
	}
}

func TestLocalValidateKey(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = w.Write([]byte(`{"data":[{"id":"Qwen/Qwen-Image-2.1"}]}`))
	}))
	defer srv.Close()

	c := NewLocal("", "", srv.URL, 1.0, 25, "aspect", "")
	if err := c.ValidateKey(context.Background()); err != nil {
		t.Fatalf("검증 실패: %v", err)
	}
	if gotPath != "/v1/models" {
		t.Fatalf("경로 오류: %s", gotPath)
	}
}
