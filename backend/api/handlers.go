package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"runtime"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/007Secret/007Secret/utils"
	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/pbkdf2"
)

const maxAttachmentSize = 10 * 1024 * 1024

// maxContentLength mirrors the client-side textarea limit so the server does not
// trust the browser to enforce it.
const maxContentLength = 10000

const (
	// secretKeyLength gives ~95 bits of entropy (62^16) so the URL identifier
	// cannot be guessed even if Redis lookup hashes were somehow observed.
	secretKeyLength      = 16
	secretPasswordLength = 6
	maxCredentialLength  = 64

	maxAttachmentNameRunes = 255
	maxAttachmentTypeBytes = 128

	// Envelope v2 layout: [1-byte version][16-byte random salt][AES-256-GCM ciphertext].
	secretEnvelopeVersion byte = 2
	secretSaltSize             = 16
	pbkdf2Iterations           = 100_000

	// maxDecompressedPayload caps gzip output to guard against decompression bombs.
	maxDecompressedPayload = 256 * 1024

	maxKeyCollisionRetries = 3
)

var (
	// pbkdf2Sem bounds concurrent CPU-heavy key derivations so request floods
	// cannot starve all cores or WebSocket heartbeats.
	pbkdf2Sem = make(chan struct{}, max(2, runtime.GOMAXPROCS(0)*2))

	// dummySalt equalizes response timing when a lookup key does not exist in Redis.
	dummySalt = func() [secretSaltSize]byte {
		var s [secretSaltSize]byte
		_, _ = io.ReadFull(rand.Reader, s[:])
		return s
	}()

	errInvalidAttachmentMetadata = errors.New("invalid attachment metadata")
)

type AttachmentMetadata struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
	Type string `json:"type"`
}

type SecretRequest struct {
	Content    string              `json:"content" binding:"required"`
	Attachment *AttachmentMetadata `json:"attachment,omitempty"`
}

type SecretResponse struct {
	Key      string `json:"key"`
	Password string `json:"password"`
}

type RetrievedSecretResponse struct {
	Content    string              `json:"content"`
	Attachment *AttachmentMetadata `json:"attachment,omitempty"`
}

type secretPayload = RetrievedSecretResponse

type ErrorResponse struct {
	Error string `json:"error"`
}

func acquirePBKDF2Slot(ctx context.Context) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case pbkdf2Sem <- struct{}{}:
		return func() { <-pbkdf2Sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func generateAlphanumericString(length int) (string, error) {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"

	result := make([]byte, length)
	alphabetLength := big.NewInt(int64(len(alphabet)))
	for i := range result {
		index, err := rand.Int(rand.Reader, alphabetLength)
		if err != nil {
			return "", err
		}
		result[i] = alphabet[index.Int64()]
	}

	return string(result), nil
}

func isAlphanumericOfLength(value string, exactLen int) bool {
	if len(value) != exactLen {
		return false
	}
	for i := 0; i < len(value); i++ {
		ch := value[i]
		isDigit := ch >= '0' && ch <= '9'
		isUpper := ch >= 'A' && ch <= 'Z'
		isLower := ch >= 'a' && ch <= 'z'
		if !isDigit && !isUpper && !isLower {
			return false
		}
	}
	return true
}

// secretStorageKey hashes the lookup key so Redis never stores either the raw
// share key or the extraction password in key names.
func secretStorageKey(key string) string {
	sum := sha256.Sum256([]byte("007secret:v2:lookup:" + key))
	return "secret:v2:" + hex.EncodeToString(sum[:])
}

func secretAAD(key string) []byte {
	return []byte("007secret:v2:aad:" + key)
}

// deriveEncryptionKey derives a 256-bit AES key from (key, password, salt)
// using PBKDF2-HMAC-SHA256.
func deriveEncryptionKey(key, password string, salt []byte) []byte {
	material := make([]byte, 0, len(key)+1+len(password))
	material = append(material, key...)
	material = append(material, 0)
	material = append(material, password...)
	return pbkdf2.Key(material, salt, pbkdf2Iterations, 32, sha256.New)
}

func compressData(data []byte) ([]byte, error) {
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	if _, err := w.Write(data); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func decompressData(data []byte) ([]byte, error) {
	b := bytes.NewReader(data)
	r, err := gzip.NewReader(b)
	if err != nil {
		return nil, err
	}
	defer r.Close()

	limited := io.LimitReader(r, maxDecompressedPayload+1)
	out, err := io.ReadAll(limited)
	if err != nil {
		return nil, err
	}
	if len(out) > maxDecompressedPayload {
		return nil, errors.New("decompressed payload exceeds limit")
	}
	return out, nil
}

// encodeSecretEnvelope compresses the serialized payload and protects it with a
// per-secret random salt, PBKDF2-SHA256 key derivation, and AES-256-GCM AEAD.
func encodeSecretEnvelope(payload []byte, key, password string) ([]byte, error) {
	compressed, err := compressData(payload)
	if err != nil {
		return nil, errors.New("Failed to compress data")
	}

	salt := make([]byte, secretSaltSize)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return nil, errors.New("Failed to generate salt")
	}

	encryptionKey := deriveEncryptionKey(key, password, salt)
	ciphertext, err := utils.EncryptDataWithAAD(compressed, encryptionKey, secretAAD(key))
	if err != nil {
		return nil, errors.New("Failed to encrypt data")
	}

	envelope := make([]byte, 0, 1+secretSaltSize+len(ciphertext))
	envelope = append(envelope, secretEnvelopeVersion)
	envelope = append(envelope, salt...)
	envelope = append(envelope, ciphertext...)
	return envelope, nil
}

// decodeSecretEnvelope authenticates and decrypts a v2 secret envelope before
// decompressing, so invalid passwords or tampered blobs fail at AEAD verification.
func decodeSecretEnvelope(envelope []byte, key, password string) (secretPayload, error) {
	if len(envelope) < 1+secretSaltSize+1 || envelope[0] != secretEnvelopeVersion {
		return secretPayload{}, errors.New("Invalid secret envelope")
	}

	salt := envelope[1 : 1+secretSaltSize]
	ciphertext := envelope[1+secretSaltSize:]
	encryptionKey := deriveEncryptionKey(key, password, salt)

	compressed, err := utils.DecryptDataWithAAD(ciphertext, encryptionKey, secretAAD(key))
	if err != nil {
		return secretPayload{}, errors.New("Failed to decrypt data")
	}

	decrypted, err := decompressData(compressed)
	if err != nil {
		return secretPayload{}, errors.New("Failed to decompress data")
	}

	var payload secretPayload
	if err := json.Unmarshal(decrypted, &payload); err != nil {
		// Secrets created before attachment support stored raw text.
		return secretPayload{Content: string(decrypted)}, nil
	}
	return payload, nil
}

func isBidiOverrideRune(r rune) bool {
	return (r >= '\u202A' && r <= '\u202E') || (r >= '\u2066' && r <= '\u2069')
}

func validateAttachmentMetadata(attachment *AttachmentMetadata) error {
	if attachment == nil {
		return nil
	}
	trimmed := strings.TrimSpace(attachment.Name)
	if trimmed == "" || trimmed == "." || trimmed == ".." ||
		utf8.RuneCountInString(attachment.Name) > maxAttachmentNameRunes ||
		strings.ContainsAny(attachment.Name, "/\\") {
		return errInvalidAttachmentMetadata
	}
	for _, r := range attachment.Name {
		if unicode.IsControl(r) || isBidiOverrideRune(r) {
			return errInvalidAttachmentMetadata
		}
	}
	if len(attachment.Type) > maxAttachmentTypeBytes {
		return errInvalidAttachmentMetadata
	}
	for _, r := range attachment.Type {
		if unicode.IsControl(r) {
			return errInvalidAttachmentMetadata
		}
	}
	if attachment.Size < 0 || attachment.Size > maxAttachmentSize {
		return errInvalidAttachmentMetadata
	}
	return nil
}

func requestContext(c *gin.Context) context.Context {
	if c != nil && c.Request != nil {
		return c.Request.Context()
	}
	return context.Background()
}

func CreateSecretHandler(c *gin.Context) {
	var req SecretRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			c.JSON(http.StatusRequestEntityTooLarge, ErrorResponse{Error: "Request body too large"})
			return
		}
		c.JSON(http.StatusBadRequest, ErrorResponse{
			Error: "Invalid request body",
		})
		return
	}
	if utf8.RuneCountInString(req.Content) > maxContentLength {
		c.JSON(http.StatusBadRequest, ErrorResponse{Error: "Content too long"})
		return
	}
	if err := validateAttachmentMetadata(req.Attachment); err != nil {
		c.JSON(http.StatusBadRequest, ErrorResponse{Error: "Invalid attachment metadata"})
		return
	}

	payload, err := json.Marshal(secretPayload{Content: req.Content, Attachment: req.Attachment})
	if err != nil {
		c.JSON(http.StatusInternalServerError, ErrorResponse{Error: "Failed to encode secret"})
		return
	}

	ctx := requestContext(c)
	releaseSlot, err := acquirePBKDF2Slot(ctx)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, ErrorResponse{Error: "Request cancelled"})
		return
	}
	defer releaseSlot()

	for attempt := 0; attempt < maxKeyCollisionRetries; attempt++ {
		key, err := generateAlphanumericString(secretKeyLength)
		if err != nil {
			c.JSON(http.StatusInternalServerError, ErrorResponse{Error: "Failed to generate key"})
			return
		}
		password, err := generateAlphanumericString(secretPasswordLength)
		if err != nil {
			c.JSON(http.StatusInternalServerError, ErrorResponse{Error: "Failed to generate password"})
			return
		}

		envelope, err := encodeSecretEnvelope(payload, key, password)
		if err != nil {
			c.JSON(http.StatusInternalServerError, ErrorResponse{Error: err.Error()})
			return
		}

		// Redis 键仅使用 key 的哈希，绝不包含明文 key 或 password
		err = utils.StoreSecret(ctx, secretStorageKey(key), envelope)
		if errors.Is(err, utils.ErrSecretAlreadyExists) {
			continue
		}
		if err != nil {
			c.JSON(http.StatusInternalServerError, ErrorResponse{Error: "Failed to store secret"})
			return
		}

		c.JSON(http.StatusOK, SecretResponse{
			Key:      key,
			Password: password,
		})
		return
	}

	c.JSON(http.StatusInternalServerError, ErrorResponse{Error: "Failed to store secret"})
}

func GetSecretHandler(c *gin.Context) {
	key := c.Query("key")

	// The extraction code is submitted in the request body, never in the URL, so
	// it cannot leak through proxy/access logs or browser history.
	var req struct {
		Password string `json:"password"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			c.JSON(http.StatusRequestEntityTooLarge, ErrorResponse{Error: "Request body too large"})
			return
		}
		c.JSON(http.StatusBadRequest, ErrorResponse{Error: "Invalid request body"})
		return
	}
	password := req.Password

	if key == "" || password == "" {
		c.JSON(http.StatusBadRequest, ErrorResponse{
			Error: "Missing key or password",
		})
		return
	}
	if len(key) > maxCredentialLength || len(password) > maxCredentialLength {
		c.JSON(http.StatusBadRequest, ErrorResponse{
			Error: "Invalid key or password",
		})
		return
	}

	ctx := requestContext(c)
	releaseSlot, err := acquirePBKDF2Slot(ctx)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, ErrorResponse{Error: "Request cancelled"})
		return
	}
	defer releaseSlot()

	if !isAlphanumericOfLength(key, secretKeyLength) || !isAlphanumericOfLength(password, secretPasswordLength) {
		_ = deriveEncryptionKey(key, password, dummySalt[:])
		c.JSON(http.StatusNotFound, ErrorResponse{
			Error: "Secret not found or already accessed",
		})
		return
	}

	storageKey := secretStorageKey(key)

	// 先读取密文并验证提取码（AES-GCM 认证解密），验证失败时返回 404 且不销毁数据，
	// 防止误输入或恶意猜测直接烧毁合法用户的秘密。
	envelope, err := utils.PeekSecret(ctx, storageKey)
	if err != nil {
		// Equalize CPU work so response timing does not reveal whether a share key is unread.
		_ = deriveEncryptionKey(key, password, dummySalt[:])
		c.JSON(http.StatusNotFound, ErrorResponse{
			Error: "Secret not found or already accessed",
		})
		return
	}

	payload, err := decodeSecretEnvelope(envelope, key, password)
	if err != nil {
		c.JSON(http.StatusNotFound, ErrorResponse{
			Error: "Secret not found or already accessed",
		})
		return
	}

	// 验证通过后原子删除；只有真正删掉该条记录的请求才能返回明文，杜绝并发双读。
	consumed, err := utils.DeleteSecret(ctx, storageKey)
	if err != nil {
		c.JSON(http.StatusInternalServerError, ErrorResponse{
			Error: "Failed to consume secret",
		})
		return
	}
	if !consumed {
		c.JSON(http.StatusNotFound, ErrorResponse{
			Error: "Secret not found or already accessed",
		})
		return
	}

	c.JSON(http.StatusOK, RetrievedSecretResponse{Content: payload.Content, Attachment: payload.Attachment})
}
