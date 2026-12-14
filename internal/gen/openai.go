package gen

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"time"
)

const (
	openAIImageGenerationEndpoint = "https://api.openai.com/v1/images/generations"
	openAIImageEditEndpoint       = "https://api.openai.com/v1/images/edits"
	openAIModelsEndpoint          = "https://api.openai.com/v1/models"
)

// OpenAI는 OpenAI Image API 및 OpenAI 호환(로컬) 이미지 서버 클라이언트입니다.
type OpenAI struct {
	APIKey string
	Model  string
	HTTP   *http.Client

	// BaseURL/Compatible/Megapixels/Steps/SizeMode/FixedSize는
	// 로컬 OpenAI 호환 서버(vllm-omni 등)용 설정입니다.
	BaseURL    string  // 정규화된 베이스 URL (예: http://localhost:8000/v1)
	Compatible bool    // 호환 모드: 파라미터/응답 형식을 로컬 서버에 맞춤
	Megapixels float64 // 호환 모드의 출력 크기 예산 (기본 1.0MP, MiniMax-H3-Image는 16MP 권장)
	Steps      int     // 호환 모드의 num_inference_steps (0이면 생략)
	SizeMode   string  // "aspect"(기본: 메가픽셀×종횡비) | "fixed"(고정 크기)
	FixedSize  string  // SizeMode=fixed일 때 요청할 정확한 크기 (예: 4096x4096)

	generationEndpoint string // 테스트용 오버라이드
	editEndpoint       string // 테스트용 오버라이드
	modelsEndpoint     string // 테스트용 오버라이드
}

// NewOpenAI는 새 OpenAI 이미지 생성 클라이언트를 생성합니다.
func NewOpenAI(apiKey, model string) *OpenAI {
	if model == "" {
		model = DefaultModelFor(ProviderOpenAI)
	}
	return &OpenAI{
		APIKey: apiKey,
		Model:  model,
		HTTP:   &http.Client{Timeout: 300 * time.Second},
	}
}

// NewLocal은 로컬 OpenAI 호환 이미지 서버(vllm-omni 등) 클라이언트를 생성합니다.
// 빈 모델은 요청에서 생략되어 서버가 로드한 모델을 사용합니다.
func NewLocal(apiKey, model, baseURL string, megapixels float64, steps int, sizeMode, fixedSize string) *OpenAI {
	if baseURL == "" {
		baseURL = "http://localhost:8000"
	}
	if megapixels <= 0 {
		megapixels = 1.0
	}
	if steps <= 0 {
		steps = 25
	}
	if sizeMode != "fixed" {
		sizeMode = "aspect"
	}
	return &OpenAI{
		APIKey:     apiKey,
		Model:      model,
		HTTP:       &http.Client{Timeout: 300 * time.Second},
		BaseURL:    normalizeBaseURL(baseURL),
		Compatible: true,
		Megapixels: megapixels,
		Steps:      steps,
		SizeMode:   sizeMode,
		FixedSize:  normalizeSize(fixedSize),
	}
}

type openAIImageRequest struct {
	Model             string  `json:"model,omitempty"`
	Prompt            string  `json:"prompt"`
	N                 int     `json:"n,omitempty"`
	Size              string  `json:"size,omitempty"`
	Quality           string  `json:"quality,omitempty"`
	OutputFormat      string  `json:"output_format,omitempty"`
	ResponseFormat    string  `json:"response_format,omitempty"`
	NumInferenceSteps int     `json:"num_inference_steps,omitempty"`
	GuidanceScale     float64 `json:"guidance_scale,omitempty"`
}

type openAIImageResponse struct {
	Data []struct {
		B64JSON string `json:"b64_json"`
		URL     string `json:"url"`
	} `json:"data"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    any    `json:"code"`
	} `json:"error"`
	Detail json.RawMessage `json:"detail"` // vllm-omni/FastAPI 오류 형식
}

// errorMessage는 OpenAI(error) 또는 FastAPI(detail) 형식의 오류 메시지를 추출합니다.
func (r *openAIImageResponse) errorMessage() string {
	if r.Error != nil && r.Error.Message != "" {
		return r.Error.Message
	}
	if len(r.Detail) > 0 {
		var s string
		if json.Unmarshal(r.Detail, &s) == nil && s != "" {
			return s
		}
		var arr []struct {
			Msg string `json:"msg"`
		}
		if json.Unmarshal(r.Detail, &arr) == nil && len(arr) > 0 {
			parts := make([]string, 0, len(arr))
			for _, e := range arr {
				if e.Msg != "" {
					parts = append(parts, e.Msg)
				}
			}
			if len(parts) > 0 {
				return strings.Join(parts, "; ")
			}
		}
		return strings.TrimSpace(string(r.Detail))
	}
	return ""
}

// label은 오류 메시지에 사용할 프로바이더 표시명입니다.
func (c *OpenAI) label() string {
	if c.Compatible {
		return "로컬 서버"
	}
	return "OpenAI"
}

func (c *OpenAI) genEndpoint() string {
	if c.generationEndpoint != "" {
		return c.generationEndpoint
	}
	if c.Compatible {
		return c.BaseURL + "/images/generations"
	}
	return openAIImageGenerationEndpoint
}

func (c *OpenAI) editEndpointURL() string {
	if c.editEndpoint != "" {
		return c.editEndpoint
	}
	if c.Compatible {
		return c.BaseURL + "/images/edits"
	}
	return openAIImageEditEndpoint
}

func (c *OpenAI) modelsEndpointURL() string {
	if c.modelsEndpoint != "" {
		return c.modelsEndpoint
	}
	if c.Compatible {
		return c.BaseURL + "/models"
	}
	return openAIModelsEndpoint + "/" + c.Model
}

// GenerateImage는 OpenAI GPT Image 또는 로컬 호환 서버로 이미지를 생성하거나 참조 이미지를 편집합니다.
func (c *OpenAI) GenerateImage(ctx context.Context, prompt string, refImages [][]byte, aspectRatio string) ([]byte, error) {
	if c.Compatible {
		if c.BaseURL == "" {
			return nil, errors.New("로컬 서버 주소가 설정되지 않았습니다. 설정에서 입력해 주세요")
		}
	} else if c.APIKey == "" {
		return nil, errors.New("OpenAI API 키가 설정되지 않았습니다. 설정에서 입력해 주세요")
	}

	fullPrompt := prompt + "\n\n" + aspectHint(aspectRatio)
	size := c.sizeFor(aspectRatio)

	var body []byte
	var contentType string
	var endpoint string
	var err error
	if len(refImages) == 0 {
		endpoint = c.genEndpoint()
		req := openAIImageRequest{
			Model:  c.Model,
			Prompt: fullPrompt,
			N:      1,
			Size:   size,
		}
		if c.Compatible {
			req.ResponseFormat = "b64_json"
			req.NumInferenceSteps = c.Steps
			req.GuidanceScale = 1.0 // Qwen-Image 2.1은 distilled — CFG 1.0 유지
		} else {
			req.Quality = "medium"
			req.OutputFormat = "png"
		}
		body, err = json.Marshal(req)
		contentType = "application/json"
	} else {
		endpoint = c.editEndpointURL()
		body, contentType, err = c.buildEditBody(fullPrompt, refImages, size)
	}
	if err != nil {
		return nil, fmt.Errorf("요청 직렬화 실패: %w", err)
	}

	var lastErr error
	backoff := 2 * time.Second
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(backoff):
			}
			backoff *= 2
		}
		img, retryable, err := c.doImageRequest(ctx, endpoint, contentType, body)
		if err == nil {
			return img, nil
		}
		lastErr = err
		if !retryable {
			return nil, err
		}
	}
	return nil, lastErr
}

func (c *OpenAI) buildEditBody(prompt string, refImages [][]byte, size string) ([]byte, string, error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)

	fields := map[string]string{
		"prompt": prompt,
		"n":      "1",
		"size":   size,
	}
	if c.Model != "" {
		fields["model"] = c.Model
	}
	if c.Compatible {
		fields["output_format"] = "png"
		fields["response_format"] = "b64_json"
		fields["guidance_scale"] = "1.0"
		if c.Steps > 0 {
			fields["num_inference_steps"] = strconv.Itoa(c.Steps)
		}
	} else {
		fields["quality"] = "medium"
		fields["output_format"] = "png"
	}
	for k, v := range fields {
		if err := w.WriteField(k, v); err != nil {
			return nil, "", err
		}
	}

	// vllm-omni는 image 필드명을 사용하고, OpenAI는 image[]를 사용합니다.
	partName := "image[]"
	if c.Compatible {
		partName = "image"
	}
	for i, img := range refImages {
		h := make(textproto.MIMEHeader)
		filename := fmt.Sprintf("reference-%d.png", i+1)
		h.Set("Content-Disposition", fmt.Sprintf("form-data; name=%q; filename=%q", partName, filename))
		h.Set("Content-Type", "image/png")
		part, err := w.CreatePart(h)
		if err != nil {
			return nil, "", err
		}
		if _, err := part.Write(img); err != nil {
			return nil, "", err
		}
	}
	if err := w.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), w.FormDataContentType(), nil
}

func (c *OpenAI) doImageRequest(ctx context.Context, endpoint, contentType string, body []byte) (img []byte, retryable bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, false, err
	}
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	req.Header.Set("Content-Type", contentType)

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, true, fmt.Errorf("네트워크 오류: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, true, fmt.Errorf("응답 읽기 실패: %w", err)
	}

	var parsed openAIImageResponse
	_ = json.Unmarshal(respBytes, &parsed)

	if resp.StatusCode != http.StatusOK {
		retryable = resp.StatusCode == 429 || resp.StatusCode >= 500
		if msg := parsed.errorMessage(); msg != "" {
			return nil, retryable, fmt.Errorf("%s 오류 (%d): %s", c.label(), resp.StatusCode, msg)
		}
		return nil, retryable, fmt.Errorf("%s 오류 (HTTP %d)", c.label(), resp.StatusCode)
	}
	if msg := parsed.errorMessage(); msg != "" {
		return nil, true, fmt.Errorf("%s 오류: %s", c.label(), msg)
	}
	if len(parsed.Data) == 0 {
		return nil, true, errors.New("응답에 이미지가 없습니다")
	}
	d := parsed.Data[0]
	if d.B64JSON != "" {
		data, err := base64.StdEncoding.DecodeString(d.B64JSON)
		if err != nil {
			return nil, false, fmt.Errorf("이미지 디코딩 실패: %w", err)
		}
		return data, false, nil
	}
	if d.URL != "" {
		data, err := decodeDataOrDownload(c.HTTP, d.URL)
		if err != nil {
			return nil, false, err
		}
		return data, false, nil
	}
	return nil, true, errors.New("응답에 이미지가 없습니다")
}

// ValidateKey는 키/서버 유효성을 확인합니다.
// 로컬 호환 모드에서는 GET {base}/models로 서버 도달 여부를 확인합니다.
func (c *OpenAI) ValidateKey(ctx context.Context) error {
	if c.Compatible {
		ep := c.modelsEndpointURL()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep, nil)
		if err != nil {
			return err
		}
		if c.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+c.APIKey)
		}
		resp, err := c.HTTP.Do(req)
		if err != nil {
			return fmt.Errorf("서버에 연결할 수 없습니다: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			return nil
		}
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return errors.New("서버가 API 키를 거부했습니다")
		}
		if resp.StatusCode == http.StatusNotFound {
			return fmt.Errorf("서버에서 /models 엔드포인트를 찾을 수 없습니다 (주소 확인: %s)", ep)
		}
		return fmt.Errorf("서버 확인 실패 (HTTP %d)", resp.StatusCode)
	}

	key := strings.TrimSpace(c.APIKey)
	if !strings.HasPrefix(key, "sk-") || len(key) < 20 {
		return errors.New("OpenAI API 키 형식이 올바르지 않습니다")
	}
	ep := c.modelsEndpointURL()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("네트워크 오류: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return errors.New("API 키가 유효하지 않거나 이 모델 권한이 없습니다")
	}
	if resp.StatusCode == http.StatusNotFound {
		return errors.New("OpenAI 계정에서 GPT Image 모델을 찾을 수 없습니다")
	}
	return fmt.Errorf("키 확인 실패 (HTTP %d)", resp.StatusCode)
}

// normalizeBaseURL은 베이스 URL을 정규화합니다 (공백/끝 슬래시 제거, /v1 보장).
func normalizeBaseURL(u string) string {
	u = strings.TrimSpace(u)
	u = strings.TrimRight(u, "/")
	if u == "" {
		return ""
	}
	if !strings.HasSuffix(u, "/v1") {
		u += "/v1"
	}
	return u
}

// parseWxH는 "WxH" 문자열을 양수 정수로 파싱합니다 (실패 시 ok=false).
func parseWxH(s string) (int, int, bool) {
	a, b, ok := strings.Cut(strings.TrimSpace(s), "x")
	if !ok {
		return 0, 0, false
	}
	w, err1 := strconv.Atoi(strings.TrimSpace(a))
	h, err2 := strconv.Atoi(strings.TrimSpace(b))
	if err1 != nil || err2 != nil || w <= 0 || h <= 0 {
		return 0, 0, false
	}
	return w, h, true
}

// ValidSize는 "WxH" 형식의 유효한 크기 문자열인지 확인합니다 (예: 4096x4096).
func ValidSize(s string) bool {
	_, _, ok := parseWxH(s)
	return ok
}

// normalizeSize는 크기 문자열을 "WxH"로 정규화합니다 (유효하지 않으면 빈 값).
func normalizeSize(s string) string {
	w, h, ok := parseWxH(s)
	if !ok {
		return ""
	}
	return strconv.Itoa(w) + "x" + strconv.Itoa(h)
}

// sizeFor는 요청에 사용할 크기를 결정합니다.
// 호환 모드에서 SizeMode=fixed이면 고정 크기를, 아니면 메가픽셀×종횡비로 계산합니다.
func (c *OpenAI) sizeFor(aspectRatio string) string {
	if c.Compatible && c.SizeMode == "fixed" && c.FixedSize != "" {
		return c.FixedSize
	}
	if c.Compatible {
		return mpSizeFor(aspectRatio, c.Megapixels)
	}
	return openAISizeFor(aspectRatio)
}

// mpSizeFor는 메가픽셀 예산 × 종횡비로 크기를 계산합니다 (32의 배수 반올림).
// Qwen-Image(1MP 기본)와 MiniMax-H3-Image(16MP)의 권장 크기 표를 모두 재현합니다.
func mpSizeFor(aspectRatio string, megapixels float64) string {
	w, h := parseAspect(aspectRatio)
	if w <= 0 || h <= 0 {
		w, h = 1, 1
	}
	if megapixels <= 0 {
		megapixels = 1.0
	}
	p := megapixels * 1024 * 1024
	ww := math.Sqrt(p * float64(w) / float64(h))
	hh := math.Sqrt(p * float64(h) / float64(w))
	return strconv.Itoa(round32(ww)) + "x" + strconv.Itoa(round32(hh))
}

// round32는 값을 32의 배수로 반올림합니다 (최소 256).
func round32(v float64) int {
	n := int(math.Round(v/32)) * 32
	if n < 256 {
		n = 256
	}
	return n
}

// openAISizeFor는 GPT Image 2가 허용하는 WxH 해상도로 종횡비를 변환합니다.
func openAISizeFor(aspectRatio string) string {
	w, h := parseAspect(aspectRatio)
	if w <= 0 || h <= 0 {
		return "1024x1024"
	}
	if w == h {
		return "1024x1024"
	}
	const maxEdge = 1792
	var pw, ph int
	if w > h {
		pw = maxEdge
		ph = int(float64(maxEdge) * float64(h) / float64(w))
	} else {
		ph = maxEdge
		pw = int(float64(maxEdge) * float64(w) / float64(h))
	}
	round16 := func(v int) int {
		if v < 640 {
			v = 640
		}
		return (v / 16) * 16
	}
	return strconv.Itoa(round16(pw)) + "x" + strconv.Itoa(round16(ph))
}
