package cli

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// `gitdr doctor` and the identity it runs as, end to end: the real SDKs and their own default
// credential chains, a fake identity service in front of a fake bucket, and what lands on stdout.
//
// Three things can happen before a bucket says anything, and a reader has to be able to tell them
// apart: the cloud refused the identity, there was no credential to present, or neither, and then
// the answer is the bucket's own.

// logOnly is in the body of every answer the fakes give. It may reach the log, on stderr, and it
// must never reach stdout.
const logOnly = "words-only-the-log-may-carry"

// outcome is what the worm check has to say about one of them.
type outcome struct {
	code         string // "null" when the bucket answered the question
	identityCode string // "null" unless the identity was refused
	verdict      string
	detail       string // the whole detail, for a refused identity
	asked        bool   // whether the bucket was asked at all
}

func refusedBy(service, identityCode string) outcome {
	return outcome{code: "identity-refused", identityCode: identityCode, verdict: "null",
		detail: "could not verify immutability: " + service + " refused this identity with " + identityCode +
			", so nothing reached the store (identity-refused)"}
}

func noCredentials() outcome {
	return outcome{code: "no-credentials", identityCode: "null", verdict: "null"}
}

func bucketSaid(code, verdict string) outcome {
	return outcome{code: code, identityCode: "null", verdict: verdict, asked: true}
}

// checkOutcome runs doctor on config with -only destination, without worm.require and with it, and
// holds the document, the exit code and stdout to want.
func checkOutcome(t *testing.T, want outcome, config func(extra string) string, asked func() int) {
	t.Helper()
	for _, require := range []bool{false, true} {
		extra := ""
		if require {
			extra = "worm:\n  require: true\n"
		}
		// A refused identity fails the check whatever worm.require says, since it could write nothing.
		// Everything else fails it only when a lock is required and was not seen.
		refused := want.code == "identity-refused"
		ok := !refused && (want.verdict == "immutable" || !require)
		wantExit, wantLine := 1, "[FAIL] worm, "
		if ok {
			wantExit, wantLine = 0, "[ok] worm, "
		}
		cfg := config(extra)

		before := asked()
		exit, out, stderr := runDoctorCLI(context.Background(), t, "-only", "destination", "-output", "json", "-config", cfg)
		rep := decodeDoctor(t, out)
		w := rep.check(t, "worm")
		if text(w.Code) != want.code || text(w.IdentityCode) != want.identityCode || text(w.Verdict) != want.verdict {
			t.Errorf("require %v: worm = code %s, identityCode %s, verdict %s; want %s, %s, %s\nstderr: %s", require,
				text(w.Code), text(w.IdentityCode), text(w.Verdict), want.code, want.identityCode, want.verdict, stderr)
		}
		if want.detail != "" && w.Detail != want.detail {
			t.Errorf("require %v: detail = %q, want %q", require, w.Detail, want.detail)
		}
		if w.OK != ok || rep.OK != ok || exit != wantExit {
			t.Errorf("require %v: worm ok %v, document ok %v, exit %d; want %v, %v, %d", require, w.OK, rep.OK, exit, ok, ok, wantExit)
		}
		if got := asked() > before; got != want.asked {
			t.Errorf("require %v: the bucket was asked: %v, want %v", require, got, want.asked)
		}
		if refused && !strings.Contains(stderr, logOnly) {
			t.Errorf("require %v: the refusal's own words are not in the log:\n%s", require, stderr)
		}

		textExit, textOut, _ := runDoctorCLI(context.Background(), t, "-only", "destination", "-config", cfg)
		if textExit != wantExit || !strings.Contains(textOut, wantLine+w.Detail+"\n") {
			t.Errorf("require %v: as text, exit %d and\n%s\nwant exit %d and the same detail after %q", require, textExit, textOut, wantExit, wantLine)
		}
		if strings.Contains(out, logOnly) || strings.Contains(textOut, logOnly) {
			t.Errorf("require %v: an answer's words reached stdout:\n%s\n%s", require, out, textOut)
		}
	}
}

// tokenFile is a short-lived identity token as something else in the pod leaves it: a file.
func tokenFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte("eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJnaXRkciJ9.c2ln"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func says(status int, contentType, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

const webPage = `<html><head><title>403 Forbidden</title></head><body>` + logOnly + `</body></html>`

// ---- Amazon S3 -----------------------------------------------------------------------------------

// fakeSTS answers AWS STS's calls by the action they name, and counts them.
type fakeSTS struct {
	*httptest.Server
	mu    sync.Mutex
	calls []string
}

func newFakeSTS(t *testing.T, web, role http.HandlerFunc) *fakeSTS {
	t.Helper()
	s := &fakeSTS{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		action := r.FormValue("Action")
		s.mu.Lock()
		s.calls = append(s.calls, action)
		s.mu.Unlock()
		switch action {
		case "AssumeRoleWithWebIdentity":
			web(w, r)
		case "AssumeRole":
			role(w, r)
		default:
			t.Errorf("the SDK asked STS for %q", action)
			w.WriteHeader(http.StatusTeapot)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *fakeSTS) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

func stsError(status int, code string) http.HandlerFunc {
	return says(status, "text/xml", `<ErrorResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><Error><Type>Sender</Type>`+
		`<Code>`+code+`</Code><Message>`+logOnly+`</Message></Error><RequestId>7d1c</RequestId></ErrorResponse>`)
}

func stsKeys(action string) http.HandlerFunc {
	return says(http.StatusOK, "text/xml", `<`+action+`Response xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><`+action+`Result>`+
		`<Credentials><AccessKeyId>ASIADOCTORTEST</AccessKeyId><SecretAccessKey>s</SecretAccessKey><SessionToken>t</SessionToken>`+
		`<Expiration>`+time.Now().Add(time.Hour).UTC().Format(time.RFC3339)+`</Expiration></Credentials></`+action+`Result></`+action+`Response>`)
}

// webIdentityEnv has the AWS SDK reach a role with an identity token in a file, and nothing else.
func webIdentityEnv(t *testing.T, sts string) {
	t.Helper()
	doctorEnv(t)
	for _, k := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"} {
		if err := os.Unsetenv(k); err != nil { // doctorEnv's t.Setenv restores it
			t.Fatal(err)
		}
	}
	t.Setenv("AWS_ENDPOINT_URL_STS", sts)
	t.Setenv("AWS_ROLE_ARN", "arn:aws:iam::111111111111:role/gitdr")
	t.Setenv("AWS_ROLE_SESSION_NAME", "gitdr")
	t.Setenv("AWS_WEB_IDENTITY_TOKEN_FILE", tokenFile(t))
	t.Setenv("AWS_MAX_ATTEMPTS", "1") // the fake answers the same every time, so a retry only adds time
}

// twoRolesEnv is the longer chain: the token reaches one role, and that role assumes the one that
// can use the bucket.
func twoRolesEnv(t *testing.T, sts string) {
	t.Helper()
	webIdentityEnv(t, sts)
	token := os.Getenv("AWS_WEB_IDENTITY_TOKEN_FILE")
	for _, k := range []string{"AWS_ROLE_ARN", "AWS_ROLE_SESSION_NAME", "AWS_WEB_IDENTITY_TOKEN_FILE"} {
		if err := os.Unsetenv(k); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(t.TempDir(), "aws-config")
	doc := "[profile first]\nrole_arn = arn:aws:iam::111111111111:role/first\nrole_session_name = gitdr\n" +
		"web_identity_token_file = " + token + "\n\n" +
		"[profile bucket]\nrole_arn = arn:aws:iam::222222222222:role/bucket\nrole_session_name = gitdr\n" +
		"source_profile = first\nexternal_id = 6f1d\n"
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CONFIG_FILE", path)
	t.Setenv("AWS_PROFILE", "bucket")
}

func TestDoctorTellsAnIdentityAWSRefusedFromTheBucketsAnswer(t *testing.T) {
	unused := func(t *testing.T) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("the SDK asked STS for %s, which this case never needs", r.FormValue("Action"))
			w.WriteHeader(http.StatusTeapot)
		}
	}
	web := func(h http.HandlerFunc) func(*testing.T) (http.HandlerFunc, http.HandlerFunc) {
		return func(t *testing.T) (http.HandlerFunc, http.HandlerFunc) { return h, unused(t) }
	}
	both := func(first, second http.HandlerFunc) func(*testing.T) (http.HandlerFunc, http.HandlerFunc) {
		return func(*testing.T) (http.HandlerFunc, http.HandlerFunc) { return first, second }
	}
	granted := stsKeys("AssumeRoleWithWebIdentity")

	for _, tc := range []struct {
		name string
		env  func(t *testing.T, sts string)
		sts  func(t *testing.T) (web, role http.HandlerFunc)
		lock http.HandlerFunc // nil leaves the bucket locked, as newDoctorStore has it
		want outcome
	}{
		{"the role does not trust this identity", webIdentityEnv, web(stsError(403, "AccessDenied")), nil, refusedBy("STS", "AccessDenied")},
		{"a token AWS could not validate", webIdentityEnv, web(stsError(400, "InvalidIdentityToken")), nil, refusedBy("STS", "InvalidIdentityToken")},
		{"a token that expired", webIdentityEnv, web(stsError(400, "ExpiredTokenException")), nil, refusedBy("STS", "ExpiredTokenException")},
		{"a claim the provider rejected", webIdentityEnv, web(stsError(403, "IDPRejectedClaim")), nil, refusedBy("STS", "IDPRejectedClaim")},
		{"the second role does not trust the first", twoRolesEnv, both(granted, stsError(403, "AccessDenied")), nil, refusedBy("STS", "AccessDenied")},
		{"the first role of two refused the token", twoRolesEnv, web(stsError(400, "InvalidIdentityToken")), nil, refusedBy("STS", "InvalidIdentityToken")},

		// An answer that says nothing about the identity is no refusal, whatever its status.
		{"AWS could not reach the token's issuer", webIdentityEnv, web(stsError(400, "IDPCommunicationError")), nil, noCredentials()},
		{"STS is switched off in the region", webIdentityEnv, web(stsError(403, "RegionDisabledException")), nil, noCredentials()},
		{"STS is throttling", webIdentityEnv, web(stsError(400, "Throttling")), nil, noCredentials()},
		{"STS failed", webIdentityEnv, web(stsError(500, "InternalFailure")), nil, noCredentials()},
		// What MinIO's STS says to a bad token, a role it does not have and a malformed request alike.
		{"MinIO's one answer", webIdentityEnv, web(stsError(400, "InvalidParameterValue")), nil, noCredentials()},
		{"a code nobody documents", webIdentityEnv, web(stsError(403, "Denied-"+logOnly)), nil, noCredentials()},
		{"a web page with a 403 where STS should be", webIdentityEnv, web(says(403, "text/html", webPage)), nil, noCredentials()},
		{"an empty 403 where STS should be", webIdentityEnv, web(says(403, "text/xml", "")), nil, noCredentials()},

		// Nothing to present.
		{"a token file that is not there", func(t *testing.T, sts string) {
			webIdentityEnv(t, sts)
			t.Setenv("AWS_WEB_IDENTITY_TOKEN_FILE", filepath.Join(t.TempDir(), "absent"))
		}, both(nil, nil), nil, noCredentials()},
		{"no credential anywhere", func(t *testing.T, sts string) {
			webIdentityEnv(t, sts)
			for _, k := range []string{"AWS_ROLE_ARN", "AWS_ROLE_SESSION_NAME", "AWS_WEB_IDENTITY_TOKEN_FILE"} {
				if err := os.Unsetenv(k); err != nil {
					t.Fatal(err)
				}
			}
		}, both(nil, nil), nil, noCredentials()},
		{"an STS nothing answers for", func(t *testing.T, _ string) { webIdentityEnv(t, "http://"+refusingAddr(t)) },
			both(nil, nil), nil, noCredentials()},

		// The identity was accepted, and the rest is the bucket's to say.
		{"the bucket's own AccessDenied", webIdentityEnv, web(granted),
			says(403, "application/xml", `<Error><Code>AccessDenied</Code><Message>`+logOnly+`</Message></Error>`), bucketSaid("AccessDenied", "unknown")},
		{"the bucket's own word on a token", webIdentityEnv, web(granted),
			says(400, "application/xml", `<Error><Code>ExpiredToken</Code><Message>`+logOnly+`</Message></Error>`), bucketSaid("ExpiredToken", "unknown")},
		{"a bucket that answers", webIdentityEnv, web(granted), nil, bucketSaid("null", "immutable")},
		{"a bucket that answers the second role", twoRolesEnv, both(granted, stsKeys("AssumeRole")), nil, bucketSaid("null", "immutable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			web, role := tc.sts(t)
			sts := newFakeSTS(t, web, role)
			tc.env(t, sts.URL)
			store := newDoctorStore(t)
			if tc.lock != nil {
				store.lock = tc.lock
			}
			checkOutcome(t, tc.want, func(extra string) string { return bucketConfig(t, store.URL, extra) },
				func() int { return store.count("lock") })
			if tc.want.asked && len(sts.seen()) == 0 {
				t.Error("the bucket was asked without STS, so this case proves nothing about the identity")
			}
		})
	}
}

// refusingAddr is a loopback address nothing listens on.
func refusingAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().String()
}

// ---- Google Cloud Storage and Azure: the clouds' own hosts ---------------------------------------

// cloudHosts sends every connection meant for one of hosts to a TLS fake answering with h, and
// refuses any other host but this machine, so nothing a test runs reaches a real cloud. The clients
// under test take their transport from http.DefaultTransport, which is what this replaces.
func cloudHosts(t *testing.T, h http.HandlerFunc, hosts ...string) {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	srv.Listener = tightListener{srv.Listener}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())

	real := http.DefaultTransport
	fake := real.(*http.Transport).Clone()
	fake.Proxy = nil
	fake.TLSClientConfig = &tls.Config{RootCAs: roots, ServerName: "example.com"} // the name httptest's certificate is for
	fake.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		if slices.Contains(hosts, host) {
			addr = srv.Listener.Addr().String()
		} else if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
			return nil, fmt.Errorf("the test dialled %s, which it has no fake for", host)
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	http.DefaultTransport = fake
	t.Cleanup(func() {
		http.DefaultTransport = real
		fake.CloseIdleConnections()
	})
}

func jsonSays(status int, body string) http.HandlerFunc {
	return says(status, "application/json", body)
}

// oauthError is RFC 6749's error answer, which Google's token services and Microsoft Entra both use.
func oauthError(status int, code string) http.HandlerFunc {
	return jsonSays(status, `{"error":"`+code+`","error_description":"`+logOnly+`"}`)
}

// writeConfig writes a config whose destination block is block, with extra after it.
func writeConfig(t *testing.T, block, extra string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gitdr.yaml")
	if err := os.WriteFile(path, []byte("destination:\n"+block+extra), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// ---- Google Cloud Storage ------------------------------------------------------------------------

const (
	googleGranted = `{"access_token":"t","issued_token_type":"urn:ietf:params:oauth:token-type:access_token","token_type":"Bearer","expires_in":3600}`
	lockedPolicy  = `{"kind":"storage#bucket","name":"b","retentionPolicy":{"retentionPeriod":"2592000","effectiveTime":"2026-10-03T12:00:00Z","isLocked":true}}`
	emptyBucket   = `{"kind":"storage#objects"}`
	gcsBlock      = "  type: gcs\n  gcs:\n    bucket: b\n"
)

// googleEnv clears the Google SDK's settings and points its default chain at the credential file
// file writes for the token service at sts.
func googleEnv(t *testing.T, sts string, file func(t *testing.T, sts string) map[string]any) {
	t.Helper()
	for _, k := range []string{"STORAGE_EMULATOR_HOST", "GOOGLE_CLOUD_QUOTA_PROJECT", "GOOGLE_CLOUD_UNIVERSE_DOMAIN",
		"GOOGLE_API_USE_CLIENT_CERTIFICATE", "GOOGLE_API_CERTIFICATE_CONFIG", "GOOGLE_API_GO_EXPERIMENTAL_DISABLE_NEW_AUTH_LIB"} {
		t.Setenv(k, "")
		if err := os.Unsetenv(k); err != nil {
			t.Fatal(err)
		}
	}
	doc, err := json.Marshal(file(t, sts))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "adc.json")
	if err := os.WriteFile(path, doc, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", path)
}

// federated is an external_account file: an identity token in a file, exchanged at Google's STS.
func federated(t *testing.T, sts string) map[string]any {
	return map[string]any{
		"type":               "external_account",
		"audience":           "//iam.googleapis.com/projects/1/locations/global/workloadIdentityPools/p/providers/x",
		"subject_token_type": "urn:ietf:params:oauth:token-type:jwt",
		"token_url":          sts + "/v1/token",
		"credential_source":  map[string]any{"file": tokenFile(t)},
	}
}

// impersonating is federated, with the token then exchanged for a service account's.
func impersonating(t *testing.T, sts string) map[string]any {
	doc := federated(t, sts)
	doc["service_account_impersonation_url"] = sts + "/v1/projects/-/serviceAccounts/gitdr@p.iam.gserviceaccount.com:generateAccessToken"
	return doc
}

// serviceAccountKey is a key file, the kind that does not expire.
func serviceAccountKey(t *testing.T, sts string) map[string]any {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]any{
		"type":           "service_account",
		"project_id":     "p",
		"private_key_id": "k",
		"private_key":    string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"client_email":   "gitdr@p.iam.gserviceaccount.com",
		"client_id":      "1",
		"token_uri":      sts + "/token",
	}
}

func TestDoctorTellsAnIdentityGoogleRefusedFromTheBucketsAnswer(t *testing.T) {
	granted := jsonSays(200, googleGranted)
	iam := func(h http.HandlerFunc) http.HandlerFunc { // the token exchange works, and h answers the second step
		return func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, ":generateAccessToken") {
				h(w, r)
				return
			}
			granted(w, r)
		}
	}
	apiError := func(status int, word string) http.HandlerFunc {
		return jsonSays(status, fmt.Sprintf(`{"error":{"code":%d,"message":"%s","status":"%s"}}`, status, logOnly, word))
	}
	bucketError := func(status int, reason string) http.HandlerFunc {
		return jsonSays(status, fmt.Sprintf(`{"error":{"code":%d,"message":"%s","errors":[{"message":"%s","domain":"global","reason":"%s"}]}}`,
			status, logOnly, logOnly, reason))
	}

	for _, tc := range []struct {
		name   string
		file   func(t *testing.T, sts string) map[string]any
		sts    http.HandlerFunc
		bucket http.HandlerFunc // nil is a bucket with a locked policy
		want   outcome
	}{
		{"the provider's condition rejects this identity", federated, oauthError(400, "unauthorized_client"), nil, refusedBy("Google", "unauthorized_client")},
		{"a token Google does not accept", federated, oauthError(400, "invalid_grant"), nil, refusedBy("Google", "invalid_grant")},
		{"a pool that is gone", federated, oauthError(400, "invalid_target"), nil, refusedBy("Google", "invalid_target")},
		{"a service account this identity may not use", impersonating, iam(apiError(403, "PERMISSION_DENIED")), nil, refusedBy("Google", "PERMISSION_DENIED")},
		{"a key that was revoked", serviceAccountKey, oauthError(400, "invalid_grant"), nil, refusedBy("Google", "invalid_grant")},

		{"a request Google could not read", federated, oauthError(400, "invalid_request"), nil, noCredentials()},
		{"Google is throttling", federated, oauthError(429, "quota_exceeded"), nil, noCredentials()},
		{"a refusal's word on a server's failure", federated, oauthError(503, "invalid_grant"), nil, noCredentials()},
		{"a code nobody documents", federated, oauthError(400, logOnly), nil, noCredentials()},
		{"a web page with a 403 where the token service should be", federated, says(403, "text/html", webPage), nil, noCredentials()},
		{"an empty 403 where the token service should be", federated, jsonSays(403, ""), nil, noCredentials()},
		{"a refusal's word in the text of another answer", federated,
			jsonSays(400, `{"error":"invalid_request","error_description":"credentials: status code 400: {\"error\":\"invalid_grant\"} `+logOnly+`"}`), nil, noCredentials()},
		{"a token file that is not there", func(t *testing.T, sts string) map[string]any {
			doc := federated(t, sts)
			doc["credential_source"] = map[string]any{"file": filepath.Join(t.TempDir(), "absent")}
			return doc
		}, granted, nil, noCredentials()},

		{"the bucket's own refusal", federated, granted, bucketError(403, "forbidden"), bucketSaid("forbidden", "null")},
		{"a bucket that is not there", federated, granted, bucketError(404, "notFound"), bucketSaid("notFound", "null")},
		{"a bucket that answers", federated, granted, nil, bucketSaid("null", "immutable")},
		{"a bucket that answers a service account", impersonating,
			iam(jsonSays(200, `{"accessToken":"t2","expireTime":"2099-01-01T00:00:00Z"}`)), nil, bucketSaid("null", "immutable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			asked, tokens := 0, map[string]int{}
			sts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				tokens[r.URL.Path]++
				mu.Unlock()
				tc.sts(w, r)
			}))
			t.Cleanup(sts.Close)
			googleEnv(t, sts.URL, tc.file)
			cloudHosts(t, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				asked++
				mu.Unlock()
				switch {
				case r.Method != http.MethodGet:
					t.Errorf("doctor sent %s %s to the bucket; it only reads", r.Method, r.URL)
					w.WriteHeader(http.StatusForbidden)
				case strings.HasSuffix(r.URL.Path, "/o"):
					jsonSays(200, emptyBucket)(w, r)
				case tc.bucket != nil:
					tc.bucket(w, r)
				default:
					jsonSays(200, lockedPolicy)(w, r)
				}
			}, "storage.googleapis.com")

			checkOutcome(t, tc.want, func(extra string) string {
				return writeConfig(t, gcsBlock, extra)
			}, func() int {
				mu.Lock()
				defer mu.Unlock()
				return asked
			})
			// checkOutcome runs doctor four times, and one run of a bucket that answers asks it twice.
			if tc.want.verdict == "immutable" {
				if asked != 8 {
					t.Errorf("the bucket got %d requests in four runs, want 8", asked)
				}
				for path, n := range tokens {
					if n != 4 {
						t.Errorf("%s was asked for a token %d times in four runs, want 4", path, n)
					}
				}
			}
		})
	}
}

// ---- Azure ---------------------------------------------------------------------------------------

// The hosts an Azure check talks to. Entra is asked for the token before anything else is dialled,
// and .invalid resolves nowhere, so even a client that ignored cloudHosts would reach nobody.
const (
	entraHost    = "entra.invalid"
	blobHost     = "gitdrdoctor.blob.core.windows.net"
	managerHost  = "management.azure.com"
	entraGranted = `{"token_type":"Bearer","expires_in":3600,"access_token":"t"}`
	lockedInARM  = `{"properties":{"immutabilityPolicy":{"properties":{"state":"Locked","immutabilityPeriodSinceCreationInDays":30}}}}`
	azureBlock   = "  type: azure\n  azure:\n    account: gitdrdoctor\n    container: backups\n"
	azurePolicy  = "    subscriptionID: 00000000-0000-0000-0000-000000000001\n    resourceGroup: backups\n"
)

// azureIdentityEnv has the Azure SDK exchange an identity token in a file at the fake Entra.
func azureIdentityEnv(t *testing.T) {
	t.Helper()
	azureEnv(t)
	t.Setenv("AZURE_TOKEN_CREDENTIALS", "WorkloadIdentityCredential")
	t.Setenv("AZURE_AUTHORITY_HOST", "https://"+entraHost+"/")
	t.Setenv("AZURE_TENANT_ID", "adfs") // the one tenant the SDK looks up at the authority itself
	t.Setenv("AZURE_CLIENT_ID", "00000000-0000-0000-0000-000000000002")
	t.Setenv("AZURE_FEDERATED_TOKEN_FILE", tokenFile(t))
}

// entraError is Entra's error answer: OAuth's fields, and its own numbers beside them.
func entraError(status int, code string, numbers ...int) http.HandlerFunc {
	body, _ := json.Marshal(map[string]any{
		"error": code, "error_description": logOnly, "error_codes": numbers, "trace_id": logOnly, "correlation_id": logOnly,
	})
	return jsonSays(status, string(body))
}

// azureCloud answers for Entra, the container and Resource Manager, by the host each is asked at.
func azureCloud(t *testing.T, token, container, manager http.HandlerFunc) (asked func() int) {
	t.Helper()
	var mu sync.Mutex
	n := 0
	cloudHosts(t, func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := strings.Cut(r.Host, ":")
		if host != entraHost {
			mu.Lock()
			n++
			mu.Unlock()
		}
		switch {
		case host == entraHost && strings.HasSuffix(r.URL.Path, "/.well-known/openid-configuration"):
			base := "https://" + entraHost + "/adfs"
			jsonSays(200, `{"issuer":"`+base+`","authorization_endpoint":"`+base+`/oauth2/authorize","token_endpoint":"`+base+`/oauth2/token"}`)(w, r)
		case host == entraHost:
			token(w, r)
		case host == blobHost && r.URL.Query().Get("comp") == "list":
			says(200, "application/xml", `<?xml version="1.0" encoding="utf-8"?><EnumerationResults ContainerName="backups"><Blobs></Blobs><NextMarker /></EnumerationResults>`)(w, r)
		case host == blobHost:
			container(w, r)
		case host == managerHost:
			manager(w, r)
		default:
			t.Errorf("doctor asked %s for %s", r.Host, r.URL)
			w.WriteHeader(http.StatusTeapot)
		}
	}, entraHost, blobHost, managerHost)
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		return n
	}
}

func TestDoctorTellsAnIdentityEntraRefusedFromTheContainersAnswer(t *testing.T) {
	granted := jsonSays(200, entraGranted)
	there := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("x-ms-has-immutability-policy", "true")
		w.WriteHeader(http.StatusOK)
	}
	locked := jsonSays(200, lockedInARM)
	azureError := func(status int, code string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("x-ms-error-code", code)
			says(status, "application/xml", `<Error><Code>`+code+`</Code><Message>`+logOnly+`</Message></Error>`)(w, r)
		}
	}

	for _, tc := range []struct {
		name                      string
		token, container, manager http.HandlerFunc
		want                      outcome
	}{
		// The three shapes one refusal has been seen in: the word and the status differ, the number says it.
		{"no federated credential matches", entraError(400, "invalid_request", 70021), there, locked, refusedBy("Microsoft Entra", "AADSTS70021")},
		{"no federated credential matches, said with a 401", entraError(401, "unauthorized_client", 70021), there, locked, refusedBy("Microsoft Entra", "AADSTS70021")},
		{"no federated credential matches the subject", entraError(401, "invalid_client", 700213), there, locked, refusedBy("Microsoft Entra", "AADSTS700213")},
		{"no such application", entraError(400, "unauthorized_client", 700016), there, locked, refusedBy("Microsoft Entra", "AADSTS700016")},

		// Entra uses the words of a refusal for its own trouble as well.
		{"Entra could not reach the token's issuer", entraError(400, "invalid_request", 50166), there, locked, noCredentials()},
		{"Entra stopped a client that asks in a loop", entraError(400, "invalid_grant", 50196), there, locked, noCredentials()},
		{"Entra is busy", entraError(400, "temporarily_unavailable", 90024), there, locked, noCredentials()},
		// A 501, since the SDK asks again for ten seconds after any other failure of a server's.
		{"a refusal's number on a server's failure", entraError(501, "invalid_client", 70021), there, locked, noCredentials()},
		{"an error with no number", oauthError(401, "invalid_client"), there, locked, noCredentials()},
		{"a web page with a 403 where Entra should be", says(403, "text/html", webPage), there, locked, noCredentials()},
		{"an empty 403 where Entra should be", jsonSays(403, ""), there, locked, noCredentials()},

		{"the container's own refusal", granted, azureError(403, "AuthorizationPermissionMismatch"), locked, bucketSaid("AuthorizationPermissionMismatch", "null")},
		{"Resource Manager's own refusal", granted, there,
			jsonSays(403, `{"error":{"code":"AuthorizationFailed","message":"`+logOnly+`"}}`), bucketSaid("AuthorizationFailed", "unknown")},
		{"a container that answers", granted, there, locked, bucketSaid("null", "immutable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			azureIdentityEnv(t)
			asked := azureCloud(t, tc.token, tc.container, tc.manager)
			checkOutcome(t, tc.want, func(extra string) string {
				return writeConfig(t, azureBlock+azurePolicy, extra)
			}, asked)
		})
	}

	t.Run("a token file that is not there", func(t *testing.T) {
		azureIdentityEnv(t)
		t.Setenv("AZURE_FEDERATED_TOKEN_FILE", filepath.Join(t.TempDir(), "absent"))
		asked := azureCloud(t, granted, there, locked)
		checkOutcome(t, noCredentials(), func(extra string) string { return writeConfig(t, azureBlock+azurePolicy, extra) }, asked)
	})
}

// ---- No answer -----------------------------------------------------------------------------------

// A token service that says nothing has not refused anybody. When the run ends first the code is
// timeout, and when nothing listens there it is no-credentials: the bucket was not asked in either.
func TestDoctorSaysWhenATokenServiceDoesNotAnswer(t *testing.T) {
	never := func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("the bucket was asked for %s", r.URL)
		w.WriteHeader(http.StatusTeapot)
	}
	serve := func(t *testing.T, h http.HandlerFunc) string {
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		return srv.URL
	}
	onGoogle := func(t *testing.T, sts string) string {
		googleEnv(t, sts, federated)
		cloudHosts(t, never, "storage.googleapis.com")
		return writeConfig(t, gcsBlock, "")
	}

	for _, tc := range []struct {
		name   string
		config func(t *testing.T, silent http.HandlerFunc) string
		want   string
	}{
		{"AWS STS is silent", func(t *testing.T, silent http.HandlerFunc) string {
			webIdentityEnv(t, serve(t, silent))
			return bucketConfig(t, serve(t, never), "")
		}, "timeout"},
		{"Google is silent", func(t *testing.T, silent http.HandlerFunc) string { return onGoogle(t, serve(t, silent)) }, "timeout"},
		{"Microsoft Entra is silent", func(t *testing.T, silent http.HandlerFunc) string {
			azureIdentityEnv(t)
			azureCloud(t, silent, never, never)
			return writeConfig(t, azureBlock+azurePolicy, "")
		}, "timeout"},
		// The library tries this one again until the run ends, and what it says then is still why.
		{"nothing listens where Google should be", func(t *testing.T, _ http.HandlerFunc) string {
			return onGoogle(t, "http://"+refusingAddr(t))
		}, "no-credentials"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			over := make(chan struct{})
			cfg := tc.config(t, func(http.ResponseWriter, *http.Request) { <-over })
			// Before the fake closes, which waits for its requests. The AWS SDK goes on with one it no
			// longer needs the answer to.
			t.Cleanup(func() { close(over) })
			exit, out, stderr := runDoctorCLI(context.Background(), t, "-only", "destination", "-output", "json", "-timeout", "500ms", "-config", cfg)
			w := decodeDoctor(t, out).check(t, "worm")
			if text(w.Code) != tc.want || w.IdentityCode != nil || w.Verdict != nil || !w.OK || exit != 0 {
				t.Errorf("worm = code %s, identityCode %s, verdict %s, ok %v, exit %d; want %s, null, null, true, 0\nstderr: %s",
					text(w.Code), text(w.IdentityCode), text(w.Verdict), w.OK, exit, tc.want, stderr)
			}
		})
	}
}

// ---- Long answers --------------------------------------------------------------------------------

// longAnswer is an answer of 64 MiB, padding between open and close, that counts the requests it got
// and what it got onto the wire before the reader hung up.
type longAnswer struct {
	status      int
	contentType string
	open, close string

	asked, written atomic.Int64
	done           chan struct{}
}

const longSize = 64 << 20

func (a *longAnswer) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	a.asked.Add(1)
	defer func() {
		select {
		case a.done <- struct{}{}:
		default: // a second request finds the signal already sent, and must not wait on it
		}
	}()
	w.Header().Set("Content-Type", a.contentType)
	w.Header().Set("Content-Length", strconv.Itoa(longSize))
	w.WriteHeader(a.status)
	chunk := []byte(strings.Repeat("x", 32<<10))
	n, err := io.WriteString(w, a.open)
	a.written.Add(int64(n))
	for pad := longSize - len(a.open) - len(a.close); pad > 0 && err == nil; {
		n, err = w.Write(chunk[:min(len(chunk), pad)])
		a.written.Add(int64(n))
		pad -= n
	}
	if err == nil {
		n, _ = io.WriteString(w, a.close)
		a.written.Add(int64(n))
	}
}

// Every answer doctor reads stops at 1 MiB, whoever gives it, and is asked for once. As in
// TestDoctorStopsReadingAnAnswerAtOneMiB, which holds the S3 store's own answers to it, the bound is
// half the answer: what it rules out is reading all of one.
func TestDoctorStopsReadingEveryCloudsAnswerAtOneMiB(t *testing.T) {
	const js, xml = "application/json", "application/xml"
	blob := func(h http.Handler) string { // a storage account on this machine, by connection string
		srv := httptest.NewUnstartedServer(h)
		srv.Listener = tightListener{srv.Listener}
		srv.Start()
		t.Cleanup(srv.Close)
		return "DefaultEndpointsProtocol=http;AccountName=devstoreaccount1;AccountKey=Z2l0ZHI=;BlobEndpoint=" + srv.URL + "/devstoreaccount1;"
	}
	google := func(t *testing.T, bucket http.HandlerFunc) string {
		sts := httptest.NewServer(jsonSays(200, googleGranted))
		t.Cleanup(sts.Close)
		googleEnv(t, sts.URL, federated)
		cloudHosts(t, bucket, "storage.googleapis.com")
		return writeConfig(t, gcsBlock, "")
	}
	azure := func(t *testing.T, token, container, manager http.HandlerFunc) string {
		azureIdentityEnv(t)
		azureCloud(t, token, container, manager)
		return writeConfig(t, azureBlock+azurePolicy, "")
	}
	never := func(w http.ResponseWriter, _ *http.Request) {
		t.Error("doctor went on past the long answer")
		w.WriteHeader(http.StatusTeapot)
	}
	granted, there := jsonSays(200, entraGranted), says(200, xml, "")

	for _, tc := range []struct {
		name   string
		long   *longAnswer
		config func(t *testing.T, long http.Handler) string
		worm   string // the worm check's code
		reads  string // what the retention check's detail ends in, when the check runs
	}{
		{"a Google bucket", &longAnswer{status: 200, contentType: js, open: `{"kind":"storage#bucket","name":"`, close: `"}`},
			func(t *testing.T, long http.Handler) string { return google(t, long.ServeHTTP) }, "too-large", ""},
		{"a Google bucket's error", &longAnswer{status: 403, contentType: js, open: `{"error":{"code":403,"message":"`, close: `","errors":[{"reason":"forbidden"}]}}`},
			func(t *testing.T, long http.Handler) string { return google(t, long.ServeHTTP) }, "too-large", ""},
		{"a Google bucket's listing", &longAnswer{status: 200, contentType: js, open: `{"kind":"storage#objects","padding":"`, close: `","items":[{"name":"k"}]}`},
			func(t *testing.T, long http.Handler) string {
				return google(t, func(w http.ResponseWriter, r *http.Request) {
					if strings.HasSuffix(r.URL.Path, "/o") {
						long.ServeHTTP(w, r)
						return
					}
					jsonSays(200, lockedPolicy)(w, r)
				})
			}, "null", "(too-large)"},
		{"a Google object", &longAnswer{status: 200, contentType: js, open: `{"kind":"storage#object","name":"k","padding":"`, close: `"}`},
			func(t *testing.T, long http.Handler) string {
				return google(t, func(w http.ResponseWriter, r *http.Request) {
					switch {
					case strings.HasSuffix(r.URL.Path, "/o"):
						jsonSays(200, `{"kind":"storage#objects","items":[{"name":"k"}]}`)(w, r)
					case strings.HasSuffix(r.URL.Path, "/o/k"):
						long.ServeHTTP(w, r)
					default:
						jsonSays(200, lockedPolicy)(w, r)
					}
				})
			}, "null", "(too-large)"},
		{"Google's token service", &longAnswer{status: 400, contentType: js, open: `{"error":"invalid_grant","error_description":"`, close: `"}`},
			func(t *testing.T, long http.Handler) string {
				sts := httptest.NewUnstartedServer(long)
				sts.Listener = tightListener{sts.Listener}
				sts.Start()
				t.Cleanup(sts.Close)
				googleEnv(t, sts.URL, federated)
				cloudHosts(t, never, "storage.googleapis.com")
				return writeConfig(t, gcsBlock, "")
			}, "no-credentials", ""},

		{"AWS STS", &longAnswer{status: 403, contentType: "text/xml", open: `<ErrorResponse><Error><Code>AccessDenied</Code><Message>`, close: `</Message></Error></ErrorResponse>`},
			func(t *testing.T, long http.Handler) string {
				sts := httptest.NewUnstartedServer(long)
				sts.Listener = tightListener{sts.Listener}
				sts.Start()
				t.Cleanup(sts.Close)
				webIdentityEnv(t, sts.URL)
				return bucketConfig(t, newDoctorStore(t).URL, "")
			}, "too-large", ""},

		{"an Azure container", &longAnswer{status: 200, contentType: xml},
			func(t *testing.T, long http.Handler) string {
				azureEnv(t)
				t.Setenv("GITDR_DESTINATION_AZURE_CONNECTIONSTRING", blob(long))
				return writeConfig(t, "  type: azure\n  azure:\n    container: backups\n", "")
			}, "too-large", ""},
		{"an Azure container's error", &longAnswer{status: 403, contentType: xml, open: `<Error><Code>AuthorizationFailure</Code><Message>`, close: `</Message></Error>`},
			func(t *testing.T, long http.Handler) string {
				azureEnv(t)
				t.Setenv("GITDR_DESTINATION_AZURE_CONNECTIONSTRING", blob(long))
				return writeConfig(t, "  type: azure\n  azure:\n    container: backups\n", "")
			}, "too-large", ""},
		{"an Azure container read with a token", &longAnswer{status: 200, contentType: xml},
			func(t *testing.T, long http.Handler) string { return azure(t, granted, long.ServeHTTP, never) }, "too-large", ""},
		{"Azure Resource Manager", &longAnswer{status: 200, contentType: js, open: `{"id":"`, close: `"}`},
			func(t *testing.T, long http.Handler) string { return azure(t, granted, there, long.ServeHTTP) }, "too-large", ""},
		{"Microsoft Entra", &longAnswer{status: 400, contentType: js, open: `{"error":"invalid_request","error_codes":[70021],"error_description":"`, close: `"}`},
			func(t *testing.T, long http.Handler) string { return azure(t, long.ServeHTTP, never, never) }, "no-credentials", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.long.done = make(chan struct{}, 1)
			cfg := tc.config(t, tc.long)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			exit, out, stderr := runDoctorCLI(ctx, t, "-only", "destination", "-output", "json", "-config", cfg)
			if tc.long.asked.Load() == 0 {
				t.Fatalf("doctor never made the read that answers long (exit %d)\n%s\n%s", exit, out, stderr)
			}
			select {
			case <-tc.long.done:
			case <-time.After(30 * time.Second):
				t.Fatal("the fake was still writing 30 seconds after doctor returned")
			}
			if got := tc.long.written.Load(); got >= longSize/2 {
				t.Errorf("the fake got %d bytes of a %d-byte answer onto the wire; doctor reads 1 MiB of one", got, longSize)
			}
			if n := tc.long.asked.Load(); n != 1 {
				t.Errorf("the long answer was asked for %d times, want once", n)
			}
			rep := decodeDoctor(t, out)
			// The AWS SDK closes a request's body as soon as an answer begins, and that body then says
			// io.EOF to a transport still checking it for more. The transport takes it for a failed
			// write and hangs up mid-answer. Only a fake on this machine answers fast enough, about
			// once in ten thousand calls on Linux.
			hungUp := tc.name == "AWS STS" && strings.Contains(stderr, "use of closed network connection")
			if w := rep.check(t, "worm"); text(w.Code) != tc.worm && (!hungUp || text(w.Code) != "no-credentials") {
				t.Errorf("worm = code %s, %q; want %s\nstderr: %.2000s", text(w.Code), w.Detail, tc.worm, stderr)
			}
			if tc.reads != "" {
				if r := rep.check(t, "retention"); text(r.Observed) != "unreadable" || !strings.HasSuffix(r.Detail, tc.reads) {
					t.Errorf("retention = %s, %q; want unreadable, ending in %s", text(r.Observed), r.Detail, tc.reads)
				}
			}
		})
	}
}
