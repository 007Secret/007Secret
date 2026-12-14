package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/007Secret/007Secret/utils"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
)

func TestGenerateAlphanumericString(t *testing.T) {
	validCode := regexp.MustCompile(`^[A-Za-z0-9]{4}$`)

	for range 1_000 {
		code, err := generateAlphanumericString(4)
		if err != nil {
			t.Fatalf("generateAlphanumericString returned an error: %v", err)
		}
		if !validCode.MatchString(code) {
			t.Fatalf("generated extraction code contains invalid characters: %q", code)
		}
	}
}

func TestSecretRequestDeclaresOptionalAttachmentMetadata(t *testing.T) {
	requestType := reflect.TypeOf(SecretRequest{})
	attachmentField, found := requestType.FieldByName("Attachment")
	if !found {
		t.Fatal("SecretRequest must declare optional attachment metadata")
	}

	if attachmentField.Tag.Get("json") != "attachment,omitempty" {
		t.Fatalf("attachment JSON tag = %q, want attachment,omitempty", attachmentField.Tag.Get("json"))
	}
}

func TestCreateSecretRejectsAttachmentLargerThanTenMegabytes(t *testing.T) {
	previousClient := utils.RedisClient
	utils.RedisClient = redis.NewClient(&redis.Options{
		Addr:        "127.0.0.1:0",
		DialTimeout: 10 * time.Millisecond,
	})
	defer func() {
		_ = utils.RedisClient.Close()
		utils.RedisClient = previousClient
	}()

	request := httptest.NewRequest(http.MethodPost, "/api/secret", strings.NewReader(`{
		"content":"report.pdf",
		"attachment":{"name":"report.pdf","size":10485761,"type":"application/pdf"}
	}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(response)
	context.Request = request

	CreateSecretHandler(context)

	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusBadRequest)
	}
}

func TestSecretHandlersRoundTripAttachmentMetadata(t *testing.T) {
	server := miniredis.RunT(t)
	previousClient := utils.RedisClient
	utils.RedisClient = redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer func() {
		_ = utils.RedisClient.Close()
		utils.RedisClient = previousClient
	}()

	createRequest := httptest.NewRequest(http.MethodPost, "/api/secret", strings.NewReader(`{
		"content":"report.pdf",
		"attachment":{"name":"report.pdf","size":10485760,"type":"application/pdf"}
	}`))
	createRequest.Header.Set("Content-Type", "application/json")
	createResponse := httptest.NewRecorder()
	createContext, _ := gin.CreateTestContext(createResponse)
	createContext.Request = createRequest
	CreateSecretHandler(createContext)

	if createResponse.Code != http.StatusOK {
		t.Fatalf("create status = %d, want %d", createResponse.Code, http.StatusOK)
	}

	var created SecretResponse
	if err := json.Unmarshal(createResponse.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	if !regexp.MustCompile(`^[A-Za-z0-9]{16}$`).MatchString(created.Key) {
		t.Fatalf("created share key = %q, want a 16-character alphanumeric key", created.Key)
	}
	if !regexp.MustCompile(`^[A-Za-z0-9]{6}$`).MatchString(created.Password) {
		t.Fatalf("created extraction code = %q, want a six-character alphanumeric code", created.Password)
	}

	// Regression guard: Redis keys must never contain the raw share key or password.
	redisKeys := server.Keys()
	if len(redisKeys) != 1 {
		t.Fatalf("redis key count = %d, want 1", len(redisKeys))
	}
	if !strings.HasPrefix(redisKeys[0], "secret:v2:") {
		t.Fatalf("redis key = %q, want secret:v2: prefix", redisKeys[0])
	}
	if strings.Contains(redisKeys[0], created.Key) || strings.Contains(redisKeys[0], created.Password) {
		t.Fatalf("redis key %q must not contain raw key or password", redisKeys[0])
	}

	// Wrong password must fail with 404 without burning the secret.
	wrongRequest := httptest.NewRequest(http.MethodPost, "/api/secret/get?key="+created.Key, strings.NewReader(`{"password":"WRONG1"}`))
	wrongRequest.Header.Set("Content-Type", "application/json")
	wrongResponse := httptest.NewRecorder()
	wrongContext, _ := gin.CreateTestContext(wrongResponse)
	wrongContext.Request = wrongRequest
	GetSecretHandler(wrongContext)
	if wrongResponse.Code != http.StatusNotFound {
		t.Fatalf("wrong password status = %d, want %d", wrongResponse.Code, http.StatusNotFound)
	}
	if len(server.Keys()) != 1 {
		t.Fatalf("wrong password must not consume secret; remaining keys = %d", len(server.Keys()))
	}

	getRequest := httptest.NewRequest(http.MethodPost, "/api/secret/get?key="+created.Key, strings.NewReader(`{"password":"`+created.Password+`"}`))
	getRequest.Header.Set("Content-Type", "application/json")
	getResponse := httptest.NewRecorder()
	getContext, _ := gin.CreateTestContext(getResponse)
	getContext.Request = getRequest
	GetSecretHandler(getContext)

	if getResponse.Code != http.StatusOK {
		t.Fatalf("get status = %d, want %d", getResponse.Code, http.StatusOK)
	}

	var retrieved RetrievedSecretResponse
	if err := json.Unmarshal(getResponse.Body.Bytes(), &retrieved); err != nil {
		t.Fatalf("decode get response: %v", err)
	}
	if retrieved.Content != "report.pdf" || retrieved.Attachment == nil {
		t.Fatalf("retrieved secret = %#v, want content and attachment", retrieved)
	}
	if got := *retrieved.Attachment; got != (AttachmentMetadata{Name: "report.pdf", Size: 10485760, Type: "application/pdf"}) {
		t.Fatalf("attachment = %#v, want report metadata", got)
	}

	// Second retrieval with the same valid credentials must fail (strictly one-time).
	replayRequest := httptest.NewRequest(http.MethodPost, "/api/secret/get?key="+created.Key, strings.NewReader(`{"password":"`+created.Password+`"}`))
	replayRequest.Header.Set("Content-Type", "application/json")
	replayResponse := httptest.NewRecorder()
	replayContext, _ := gin.CreateTestContext(replayResponse)
	replayContext.Request = replayRequest
	GetSecretHandler(replayContext)
	if replayResponse.Code != http.StatusNotFound {
		t.Fatalf("replay status = %d, want %d", replayResponse.Code, http.StatusNotFound)
	}
}

func TestSecretEnvelopeRoundTripAndTamperRejection(t *testing.T) {
	for _, test := range []struct {
		name      string
		plaintext string
		want      secretPayload
	}{
		{
			name:      "text payload",
			plaintext: `{"content":"secret text"}`,
			want:      secretPayload{Content: "secret text"},
		},
		{
			name:      "attachment payload",
			plaintext: `{"content":"report.pdf","attachment":{"name":"report.pdf","size":3,"type":"application/pdf"}}`,
			want: secretPayload{
				Content:    "report.pdf",
				Attachment: &AttachmentMetadata{Name: "report.pdf", Size: 3, Type: "application/pdf"},
			},
		},
		{
			name:      "legacy plain text",
			plaintext: "旧版秘密内容",
			want:      secretPayload{Content: "旧版秘密内容"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			envelope, err := encodeSecretEnvelope([]byte(test.plaintext), "share-key-123456", "Pass99")
			if err != nil {
				t.Fatal(err)
			}
			got, err := decodeSecretEnvelope(envelope, "share-key-123456", "Pass99")
			if err != nil || !reflect.DeepEqual(got, test.want) {
				t.Fatalf("decode = %#v, %v; want %#v, nil", got, err, test.want)
			}

			// Wrong password must fail authentication.
			if got, err = decodeSecretEnvelope(envelope, "share-key-123456", "Wrong1"); err == nil || err.Error() != "Failed to decrypt data" || !reflect.DeepEqual(got, secretPayload{}) {
				t.Fatalf("wrong password: got %#v, %v; want empty payload and decryption error", got, err)
			}

			// Wrong key (AAD mismatch) must fail authentication.
			if got, err = decodeSecretEnvelope(envelope, "other-key-654321", "Pass99"); err == nil || err.Error() != "Failed to decrypt data" || !reflect.DeepEqual(got, secretPayload{}) {
				t.Fatalf("wrong key: got %#v, %v; want empty payload and decryption error", got, err)
			}

			// Tampered ciphertext byte must fail authentication.
			tampered := append([]byte(nil), envelope...)
			tampered[len(tampered)-1] ^= 0xff
			if _, err = decodeSecretEnvelope(tampered, "share-key-123456", "Pass99"); err == nil {
				t.Fatal("tampered envelope should fail decryption")
			}
		})
	}

	if _, err := decodeSecretEnvelope([]byte("short"), "k", "p"); err == nil {
		t.Fatal("truncated envelope should fail")
	}

	// Decompression bomb guard: oversized compressed payload must be rejected.
	oversized, err := compressData([]byte(strings.Repeat("A", maxDecompressedPayload+1024)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decompressData(oversized); err == nil {
		t.Fatal("oversized gzip payload should be rejected")
	}
}

func TestConcurrentGetSecretAllowsSingleWinner(t *testing.T) {
	server := miniredis.RunT(t)
	previousClient := utils.RedisClient
	utils.RedisClient = redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer func() {
		_ = utils.RedisClient.Close()
		utils.RedisClient = previousClient
	}()

	createReq := httptest.NewRequest(http.MethodPost, "/api/secret", strings.NewReader(`{"content":"atomic-once"}`))
	createReq.Header.Set("Content-Type", "application/json")
	createRec := httptest.NewRecorder()
	createCtx, _ := gin.CreateTestContext(createRec)
	createCtx.Request = createReq
	CreateSecretHandler(createCtx)
	if createRec.Code != http.StatusOK {
		t.Fatalf("create status = %d, want 200", createRec.Code)
	}
	var created SecretResponse
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}

	const contenders = 8
	var okCount, notFoundCount atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(contenders)
	for range contenders {
		go func() {
			defer wg.Done()
			<-start
			req := httptest.NewRequest(http.MethodPost, "/api/secret/get?key="+created.Key, strings.NewReader(`{"password":"`+created.Password+`"}`))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(rec)
			ctx.Request = req
			GetSecretHandler(ctx)
			switch rec.Code {
			case http.StatusOK:
				okCount.Add(1)
			case http.StatusNotFound:
				notFoundCount.Add(1)
			default:
				t.Errorf("unexpected status %d", rec.Code)
			}
		}()
	}
	close(start)
	wg.Wait()

	if okCount.Load() != 1 || notFoundCount.Load() != contenders-1 {
		t.Fatalf("winners = %d, misses = %d; want 1 winner and %d misses", okCount.Load(), notFoundCount.Load(), contenders-1)
	}
}

func TestValidateAttachmentMetadataRejectsSpoofingAndOversizedFields(t *testing.T) {
	for _, bad := range []*AttachmentMetadata{
		{Name: "..", Size: 10, Type: "text/plain"},
		{Name: "report_\u202Efdp.exe", Size: 10, Type: "application/pdf"},
		{Name: "bad\x00name.txt", Size: 10, Type: "text/plain"},
		{Name: strings.Repeat("a", maxAttachmentNameRunes+1), Size: 10, Type: "text/plain"},
		{Name: "ok.txt", Size: 10, Type: strings.Repeat("t", maxAttachmentTypeBytes+1)},
	} {
		if err := validateAttachmentMetadata(bad); err == nil {
			t.Fatalf("expected invalid metadata error for %#v", bad)
		}
	}
}
