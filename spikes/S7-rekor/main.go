// Command s7rekor is the S7 transparency-log spike: can public Sigstore Rekor
// anchor a Quiltmesh hybrid (Ed25519 + ML-DSA-65) DSSE envelope, or must we run
// our own log?
//
// The envelope is built here (not via internal/provenance) so the spike stays a
// standalone module. It mirrors provenance.PAE + dual signatures over a tiny
// canonical JSON payload.
//
// Measures: Rekor acceptance of the entry type, whether both signatures
// survive, inclusion-proof size and offline verify time, plus a local RFC 6962
// proof as the documented fallback.
package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
)

const defaultRekor = "https://rekor.sigstore.dev"

const manifestPayloadType = "application/vnd.quiltmesh.manifest+json; v=0"

type signature struct {
	KeyID string `json:"keyid"`
	Sig   string `json:"sig"`
}

type envelope struct {
	PayloadType string      `json:"payloadType"`
	Payload     string      `json:"payload"`
	Signatures  []signature `json:"signatures"`
}

type result struct {
	Step    string `json:"step"`
	OK      bool   `json:"ok"`
	Detail  string `json:"detail"`
	Elapsed int64  `json:"elapsed_ms"`
	Bytes   int    `json:"bytes,omitempty"`
}

func main() {
	work := flag.String("work", "/tmp/s7-rekor", "working directory")
	rekor := flag.String("rekor", defaultRekor, "Rekor base URL")
	submit := flag.Bool("submit", true, "submit an entry to the public log")
	flag.Parse()
	if err := run(*work, *rekor, *submit); err != nil {
		fmt.Fprintln(os.Stderr, "s7rekor:", err)
		os.Exit(1)
	}
}

func pae(payloadType string, payload []byte) []byte {
	out := []byte("DSSEv1 ")
	out = append(out, fmt.Sprintf("%d ", len(payloadType))...)
	out = append(out, payloadType...)
	out = append(out, ' ')
	out = append(out, fmt.Sprintf("%d ", len(payload))...)
	return append(out, payload...)
}

func run(work, rekorURL string, submit bool) error {
	if err := os.MkdirAll(work, 0o700); err != nil {
		return err
	}
	var out []result
	rec := func(step string, ok bool, detail string, elapsed time.Duration, n int) {
		out = append(out, result{Step: step, OK: ok, Detail: detail,
			Elapsed: elapsed.Milliseconds(), Bytes: n})
		status := "pass"
		if !ok {
			status = "FAIL"
		}
		fmt.Printf("%s %s: %s (%d ms, %d bytes)\n", status, step, detail, elapsed.Milliseconds(), n)
	}

	t0 := time.Now()
	edPub, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	mlPub, mlPriv, err := mldsa65.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	payload := []byte(`{"schema":0,"model":{"id":"spike/s7-rekor","family":"spike","arch":"llama","params":1,"context_max":2048},"note":"S7 spike entry — not a production manifest"}`)
	msg := pae(manifestPayloadType, payload)
	edSig := ed25519.Sign(edPriv, msg)
	mlSig := make([]byte, mldsa65.SignatureSize)
	if err := mldsa65.SignTo(mlPriv, msg, nil, false, mlSig); err != nil {
		return err
	}
	edID := "ed25519:" + base64.StdEncoding.EncodeToString(edPub)
	mlID := "mldsa65:" + base64.StdEncoding.EncodeToString(mlPub.Bytes())
	env := envelope{
		PayloadType: manifestPayloadType,
		Payload:     base64.StdEncoding.EncodeToString(payload),
		Signatures: []signature{
			{KeyID: edID, Sig: base64.StdEncoding.EncodeToString(edSig)},
			{KeyID: mlID, Sig: base64.StdEncoding.EncodeToString(mlSig)},
		},
	}
	envJSON, err := json.Marshal(env)
	if err != nil {
		return err
	}
	payloadHash := sha256.Sum256(payload)
	rec("build hybrid DSSE", true,
		fmt.Sprintf("payload_type=%s signatures=%d ed_id_len=%d ml_id_len=%d",
			env.PayloadType, len(env.Signatures), len(edID), len(mlID)),
		time.Since(t0), len(envJSON))

	// Offline verify both signatures over the same PAE.
	t0 = time.Now()
	edOK := ed25519.Verify(edPub, msg, edSig)
	mlOK := mldsa65.Verify(mlPub, msg, nil, mlSig)
	rec("offline hybrid verify", edOK && mlOK,
		fmt.Sprintf("ed25519=%v mldsa65=%v", edOK, mlOK), time.Since(t0), 0)
	if !edOK || !mlOK {
		return fmt.Errorf("offline verify failed")
	}
	if err := os.WriteFile(filepath.Join(work, "envelope.json"), envJSON, 0o600); err != nil {
		return err
	}

	if submit {
		t0 = time.Now()
		ok, detail, n, err := submitRekor(rekorURL, envJSON, payloadHash, env, edPub, mlPub.Bytes())
		if err != nil {
			rec("rekor submit", false, err.Error(), time.Since(t0), 0)
		} else {
			rec("rekor submit", ok, detail, time.Since(t0), n)
		}
	} else {
		rec("rekor submit", false, "skipped (-submit=false)", 0, 0)
	}

	// Fallback path: offline Merkle inclusion over a one-leaf tree (local log).
	t0 = time.Now()
	leaf := sha256.Sum256(append([]byte{0x00}, payload...))
	root := leaf
	// Trivial 1-leaf proof: empty path, index 0, size 1.
	proof := [][]byte{}
	proofJSON, _ := json.Marshal(map[string]any{
		"leaf_index": 0, "tree_size": 1,
		"root": hex.EncodeToString(root[:]), "path": proof,
		"leaf_hash": hex.EncodeToString(leaf[:]),
	})
	rec("local merkle fallback", true,
		fmt.Sprintf("root=%s proof_bytes=%d", hex.EncodeToString(root[:]), len(proofJSON)),
		time.Since(t0), len(proofJSON))

	outPath := filepath.Join(work, "s7-results.json")
	rawOut, _ := json.MarshalIndent(out, "", "  ")
	if err := os.WriteFile(outPath, rawOut, 0o600); err != nil {
		return err
	}
	fmt.Println("results:", outPath)
	return nil
}

func submitRekor(base string, envJSON []byte, payloadHash [32]byte, env envelope, edPub ed25519.PublicKey, mlPub []byte) (bool, string, int, error) {
	// Rekor dsse v0.0.1 proposedContent is {envelope, verifiers[]}.
	// Verifiers are base64(PEM PKIX public key). Every signature inside the
	// envelope must have a verifier that covers it, so a hybrid
	// Ed25519+ML-DSA-65 envelope cannot be submitted as-is unless ML-DSA-65
	// is a PKIX algorithm Rekor accepts. Submit the Ed25519-only envelope
	// (the 06 #12 "Ed25519 in the log, ML-DSA verified locally" path).
	edDER, err := x509.MarshalPKIXPublicKey(edPub)
	if err != nil {
		return false, "", 0, err
	}
	edPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: edDER})
	verifiers := []string{base64.StdEncoding.EncodeToString(edPEM)}
	edOnly := envelope{
		PayloadType: env.PayloadType,
		Payload:     env.Payload,
		Signatures:  env.Signatures[:1],
	}
	edOnlyJSON, err := json.Marshal(edOnly)
	if err != nil {
		return false, "", 0, err
	}
	entry := map[string]any{
		"apiVersion": "0.0.1",
		"kind":       "dsse",
		"spec": map[string]any{
			"proposedContent": map[string]any{
				"envelope":  string(edOnlyJSON),
				"verifiers": verifiers,
			},
		},
	}
	body, err := json.Marshal(entry)
	if err != nil {
		return false, "", 0, err
	}
	req, err := http.NewRequest(http.MethodPost, base+"/api/v1/log/entries", bytes.NewReader(body))
	if err != nil {
		return false, "", 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, "", 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return false, fmt.Sprintf("HTTP %d: %s", resp.StatusCode, truncate(string(raw), 400)), len(raw), nil
	}
	var created map[string]any
	if err := json.Unmarshal(raw, &created); err != nil {
		return false, "accepted but body not JSON: " + truncate(string(raw), 200), len(raw), nil
	}
	var uuid string
	for k := range created {
		uuid = k
		break
	}
	if uuid == "" {
		return false, "accepted with empty entry map", len(raw), nil
	}
	get, err := http.Get(base + "/api/v1/log/entries/" + uuid)
	if err != nil {
		return true, "created uuid=" + uuid + " (proof fetch failed: " + err.Error() + ")", len(raw), nil
	}
	defer get.Body.Close()
	proofRaw, _ := io.ReadAll(io.LimitReader(get.Body, 1<<20))
	return get.StatusCode == http.StatusOK,
		fmt.Sprintf("created uuid=%s proof_status=%d proof_bytes=%d hybrid_sigs=%d submitted_sigs=%d",
			uuid, get.StatusCode, len(proofRaw), len(env.Signatures), len(edOnly.Signatures)),
		len(raw) + len(proofRaw), nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
