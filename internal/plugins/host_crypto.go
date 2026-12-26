package plugins

import (
	"context"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math/big"

	"golang.org/x/crypto/blowfish" //nolint:staticcheck // bcrypt_pbkdf for OpenSSH private keys is defined on Blowfish.
)

var errCryptoInput = errors.New("invalid cryptographic input")

// callCrypto provides bounded, stateless operations to hosted guests. Key
// material stays in the caller and the return value, with no host persistence.
func callCrypto(ctx context.Context, name string, args []json.RawMessage) (any, error) {
	arg := func(index int) []byte {
		value, ok := tcpArg[string](args, index)
		if !ok || len(value) > base64.StdEncoding.EncodedLen(256<<10) {
			return nil
		}
		decoded, err := base64.StdEncoding.Strict().DecodeString(value)
		if err != nil {
			return nil
		}
		return decoded
	}
	encode := base64.StdEncoding.EncodeToString
	switch name {
	case "crypto.random":
		n, ok := tcpArg[int](args, 0)
		if !ok || n < 1 || n > 4096 {
			break
		}
		bytes := make([]byte, n)
		if _, err := rand.Read(bytes); err != nil {
			return nil, err
		}
		return encode(bytes), nil
	case "crypto.sha256":
		if input := arg(0); input != nil {
			digest := sha256.Sum256(input)
			return encode(digest[:]), nil
		}
	case "crypto.hmac256", "crypto.verifyHmac256":
		key, input := arg(0), arg(1)
		if len(key) < 16 || len(key) > 128 || input == nil {
			break
		}
		h := hmac.New(sha256.New, key)
		_, _ = h.Write(input)
		digest := h.Sum(nil)
		if name == "crypto.verifyHmac256" {
			return hmac.Equal(digest, arg(2)), nil
		}
		return encode(digest), nil
	case "crypto.x25519Public", "crypto.x25519Shared":
		curve := ecdh.X25519()
		key, err := curve.NewPrivateKey(arg(0))
		if err != nil {
			break
		}
		if name == "crypto.x25519Public" {
			return encode(key.PublicKey().Bytes()), nil
		}
		peer, err := curve.NewPublicKey(arg(1))
		if err != nil {
			break
		}
		shared, err := key.ECDH(peer)
		if err != nil {
			break
		}
		return encode(shared), nil
	case "crypto.ed25519Verify":
		public, data, sig := arg(0), arg(1), arg(2)
		if len(public) != ed25519.PublicKeySize || data == nil || len(sig) != ed25519.SignatureSize {
			break
		}
		return ed25519.Verify(ed25519.PublicKey(public), data, sig), nil
	case "crypto.ed25519Public", "crypto.ed25519Sign":
		seed := arg(0)
		if len(seed) != ed25519.SeedSize {
			break
		}
		key := ed25519.NewKeyFromSeed(seed)
		if name == "crypto.ed25519Public" {
			return encode(key.Public().(ed25519.PublicKey)), nil
		}
		data := arg(1)
		if data == nil {
			break
		}
		return encode(ed25519.Sign(key, data)), nil
	case "crypto.rsa256Verify", "crypto.rsa256Sign":
		modulus, exponent := arg(0), arg(1)
		if len(modulus) == 0 || len(modulus) > 1025 || len(exponent) == 0 || len(exponent) > 4 {
			break
		}
		n := new(big.Int).SetBytes(modulus)
		bits := n.BitLen()
		if bits < 2048 || bits > 8192 {
			break
		}
		e := new(big.Int).SetBytes(exponent)
		if !e.IsInt64() || e.Int64() < 3 || e.Int64() > 1<<31-1 || e.Bit(0) == 0 {
			break
		}
		key := rsa.PublicKey{N: n, E: int(e.Int64())}
		if name == "crypto.rsa256Verify" {
			data, signature := arg(2), arg(3)
			if data == nil || len(signature) == 0 || len(signature) > key.Size() {
				break
			}
			digest := sha256.Sum256(data)
			padded := make([]byte, key.Size())
			copy(padded[len(padded)-len(signature):], signature)
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return rsa.VerifyPKCS1v15(&key, crypto.SHA256, digest[:], padded) == nil, nil
		}
		d, p, q, data := arg(2), arg(3), arg(4), arg(5)
		if len(d) == 0 || len(d) > 1025 || len(p) == 0 || len(p) > 1025 || len(q) == 0 || len(q) > 1025 || data == nil {
			break
		}
		dInt, pInt, qInt := new(big.Int).SetBytes(d), new(big.Int).SetBytes(p), new(big.Int).SetBytes(q)
		if dInt.Sign() == 0 || dInt.Cmp(n) >= 0 || pInt.BitLen() < 2 || qInt.BitLen() < 2 ||
			pInt.BitLen()+qInt.BitLen() > bits+1 ||
			new(big.Int).Mul(pInt, qInt).Cmp(n) != 0 {
			break
		}
		private := &rsa.PrivateKey{PublicKey: key, D: dInt, Primes: []*big.Int{pInt, qInt}}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := private.Validate(); err != nil {
			break
		}
		digest := sha256.Sum256(data)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		signature, err := rsa.SignPKCS1v15(rand.Reader, private, crypto.SHA256, digest[:])
		if err != nil {
			break
		}
		return encode(signature), nil
	case "crypto.aesCTR":
		key, iv, data := arg(0), arg(1), arg(2)
		block, err := aes.NewCipher(key)
		if err != nil || len(iv) != aes.BlockSize || data == nil {
			break
		}
		cipher.NewCTR(block, iv).XORKeyStream(data, data)
		return encode(data), nil
	case "crypto.bcryptPBKDF":
		pass, salt := arg(0), arg(1)
		rounds, roundsOK := tcpArg[int](args, 2)
		length, lengthOK := tcpArg[int](args, 3)
		if !roundsOK || !lengthOK || rounds < 1 || rounds > 128 || length < 1 || length > 64 ||
			len(pass) < 1 || len(pass) > 1024 || len(salt) < 16 || len(salt) > 64 {
			break
		}
		derived, err := bcryptPBKDF(ctx, pass, salt, rounds, length)
		if err != nil {
			return nil, err
		}
		return encode(derived), nil
	}
	return nil, errCryptoInput
}

// bcryptPBKDF implements the OpenBSD password-based key derivation function
// using the audited Blowfish primitives, with parameters bounded by callCrypto.
func bcryptPBKDF(ctx context.Context, password, salt []byte, rounds, length int) ([]byte, error) {
	const blockSize = 32
	blocks := (length + blockSize - 1) / blockSize
	key := make([]byte, blocks*blockSize)
	passHash := sha512.Sum512(password)
	input := make([]byte, len(salt)+4)
	copy(input, salt)
	for block := 0; block < blocks; block++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		binary.BigEndian.PutUint32(input[len(salt):], uint32(block+1))
		saltHash := sha512.Sum512(input)
		value := bcryptPBKDFBlock(passHash, saltHash)
		combined := value
		for round := 1; round < rounds; round++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			value = bcryptPBKDFBlock(passHash, sha512.Sum512(value[:]))
			for i, b := range value {
				combined[i] ^= b
			}
		}
		for i, b := range combined {
			key[i*blocks+block] = b
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return key[:length], nil
}

func bcryptPBKDFBlock(pass, salt [64]byte) [32]byte {
	blow, err := blowfish.NewSaltedCipher(pass[:], salt[:])
	if err != nil {
		panic(err)
	} // The fixed input arrays are valid Blowfish parameters.
	for i := 0; i < 64; i++ {
		blowfish.ExpandKey(salt[:], blow)
		blowfish.ExpandKey(pass[:], blow)
	}
	var output [32]byte
	copy(output[:], "OxychromaticBlowfishSwatDynamite")
	for i := 0; i < len(output); i += blowfish.BlockSize {
		block := output[i : i+blowfish.BlockSize]
		for round := 0; round < 64; round++ {
			blow.Encrypt(block, block)
		}
	}
	for i := 0; i < len(output); i += 4 {
		binary.LittleEndian.PutUint32(output[i:], binary.BigEndian.Uint32(output[i:]))
	}
	return output
}
