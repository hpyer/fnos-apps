package privilege

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
)

// CredentialError represents a client-facing credential channel failure.
type CredentialError struct {
	Message string
	Status  int
}

func (e *CredentialError) Error() string { return e.Message }

// EncryptedCredential matches the payload produced by @fnos/privilege/client.
type EncryptedCredential struct {
	EphemeralPublicKey string `json:"ephemeralPublicKey"`
	IV                 string `json:"iv"`
	Tag                string `json:"tag"`
	Data               string `json:"data"`
}

// CredentialKey holds an ephemeral P-256 key pair for one-time credential exchange.
type CredentialKey struct {
	PrivateKey *ecdh.PrivateKey
	PublicKey  string
}

type jwkPublic struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

// CreateCredentialKey generates a fresh P-256 ECDH key pair and serializes the public JWK.
func CreateCredentialKey() (*CredentialKey, error) {
	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	pub := priv.PublicKey().Bytes() // 0x04 || X(32) || Y(32)
	jwk := jwkPublic{
		Kty: "EC",
		Crv: "P-256",
		X:   base64.RawURLEncoding.EncodeToString(pub[1:33]),
		Y:   base64.RawURLEncoding.EncodeToString(pub[33:65]),
	}
	raw, err := json.Marshal(jwk)
	if err != nil {
		return nil, err
	}
	return &CredentialKey{
		PrivateKey: priv,
		PublicKey:  string(raw),
	}, nil
}

// DecryptCredential decrypts an encrypted admin password using privateKey.
// If encrypted is nil, it returns an empty password without error (plaintext passwords are ignored).
func DecryptCredential(encrypted *EncryptedCredential, privateKey *ecdh.PrivateKey) (string, error) {
	if encrypted == nil {
		return "", nil
	}
	if privateKey == nil {
		return "", &CredentialError{Message: "凭据通道未就绪，请刷新页面后重试", Status: http.StatusConflict}
	}
	if encrypted.EphemeralPublicKey == "" || encrypted.IV == "" || encrypted.Tag == "" || encrypted.Data == "" {
		return "", &CredentialError{Message: "凭据格式无效", Status: http.StatusBadRequest}
	}
	rawPoint, err := base64.StdEncoding.DecodeString(encrypted.EphemeralPublicKey)
	if err != nil {
		return "", &CredentialError{Message: "凭据公钥格式无效", Status: http.StatusBadRequest}
	}
	if len(rawPoint) == 33 && (rawPoint[0] == 0x02 || rawPoint[0] == 0x03) {
		x, y := elliptic.UnmarshalCompressed(elliptic.P256(), rawPoint)
		if x == nil {
			return "", &CredentialError{Message: "凭据公钥格式无效", Status: http.StatusBadRequest}
		}
		uncompressed := make([]byte, 65)
		uncompressed[0] = 0x04
		x.FillBytes(uncompressed[1:33])
		y.FillBytes(uncompressed[33:65])
		rawPoint = uncompressed
	}
	if len(rawPoint) != 65 || rawPoint[0] != 0x04 {
		return "", &CredentialError{Message: "凭据公钥格式无效", Status: http.StatusBadRequest}
	}
	remotePub, err := ecdh.P256().NewPublicKey(rawPoint)
	if err != nil {
		return "", &CredentialError{Message: "凭据公钥格式无效", Status: http.StatusBadRequest}
	}
	shared, err := privateKey.ECDH(remotePub)
	if err != nil {
		return "", &CredentialError{Message: "凭据解密失败，请刷新页面后重试", Status: http.StatusBadRequest}
	}
	aesKey, err := hkdf.Key(sha256.New, shared, make([]byte, 32), "", 32)
	if err != nil {
		return "", &CredentialError{Message: "凭据解密失败，请刷新页面后重试", Status: http.StatusBadRequest}
	}
	iv, err := base64.StdEncoding.DecodeString(encrypted.IV)
	if err != nil {
		return "", &CredentialError{Message: "凭据解密失败，请刷新页面后重试", Status: http.StatusBadRequest}
	}
	tag, err := base64.StdEncoding.DecodeString(encrypted.Tag)
	if err != nil {
		return "", &CredentialError{Message: "凭据解密失败，请刷新页面后重试", Status: http.StatusBadRequest}
	}
	ciphertext, err := base64.StdEncoding.DecodeString(encrypted.Data)
	if err != nil {
		return "", &CredentialError{Message: "凭据解密失败，请刷新页面后重试", Status: http.StatusBadRequest}
	}
	block, err := aes.NewCipher(aesKey)
	if err != nil {
		return "", &CredentialError{Message: "凭据解密失败，请刷新页面后重试", Status: http.StatusBadRequest}
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil || len(iv) != gcm.NonceSize() || len(tag) != gcm.Overhead() {
		return "", &CredentialError{Message: "凭据解密失败，请刷新页面后重试", Status: http.StatusBadRequest}
	}
	combined := make([]byte, 0, len(ciphertext)+len(tag))
	combined = append(combined, ciphertext...)
	combined = append(combined, tag...)
	plain, err := gcm.Open(nil, iv, combined, nil)
	if err != nil {
		return "", &CredentialError{Message: "凭据解密失败，请刷新页面后重试", Status: http.StatusBadRequest}
	}
	text := string(plain)
	if len(text) > 512 {
		text = text[:512]
	}
	return text, nil
}
