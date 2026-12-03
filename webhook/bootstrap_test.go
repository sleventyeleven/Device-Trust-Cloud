package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"

	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/testsecret"
)

// Every value is generated when the test binary starts; nothing secret-shaped is in the source.
var (
	bsPrefix = "/dtw/" + strings.ToLower(testsecret.Hostname())
	bsSecret = "dtw-" + strings.ToLower(testsecret.Hostname()) + "/devices"
)

type fakeParams struct {
	values map[string]string
	err    error
	asked  []string
}

func (f *fakeParams) GetParameters(_ context.Context, in *ssm.GetParametersInput, _ ...func(*ssm.Options)) (*ssm.GetParametersOutput, error) {
	f.asked = in.Names
	if f.err != nil {
		return nil, f.err
	}
	if !aws.ToBool(in.WithDecryption) {
		panic("bootstrap must ask for decryption")
	}
	out := &ssm.GetParametersOutput{}
	for _, n := range in.Names {
		if v, ok := f.values[n]; ok {
			out.Parameters = append(out.Parameters, ssmtypes.Parameter{Name: aws.String(n), Value: aws.String(v)})
		} else {
			out.InvalidParameters = append(out.InvalidParameters, n)
		}
	}
	return out, nil
}

type fakeSecret struct {
	value string
	err   error
}

func (f *fakeSecret) GetSecretValue(_ context.Context, _ *secretsmanager.GetSecretValueInput, _ ...func(*secretsmanager.Options)) (*secretsmanager.GetSecretValueOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &secretsmanager.GetSecretValueOutput{SecretString: aws.String(f.value)}, nil
}

// fakePEM makes something shaped like a PEM block around generated text.
func fakePEM(kind string) string {
	return "-----BEGIN " + kind + "-----\n" + testsecret.Token() + "\n" + testsecret.Token() + "\n-----END " + kind + "-----"
}

func bsParams() map[string]string {
	return map[string]string{
		bsPrefix + "/root-crt":         fakePEM("CERTIFICATE") + "\n",   // Parameter Store keeps the trailing newline
		bsPrefix + "/intermediate-crt": fakePEM("CERTIFICATE") + "\n\n", // and a value can have more than one
		bsPrefix + "/webhook-chain":    strings.ReplaceAll(fakePEM("CERTIFICATE")+"\n"+fakePEM("CERTIFICATE"), "\n", "\r\n") + "\r\n",
		bsPrefix + "/webhook-key":      fakePEM("PRIVATE KEY"),
		bsPrefix + "/decrypter-crt":    fakePEM("CERTIFICATE") + "\n",
		bsPrefix + "/decrypter-key":    fakePEM("PRIVATE KEY") + "\n",
	}
}

const bsCAJSON = `{"authority":{"provisioners":[{"name":"a","decrypterCertificate":"@@DTW_DECRYPTER_CERT_B64@@","decrypterKeyPEM":"@@DTW_DECRYPTER_KEY_B64@@"},{"name":"b","decrypterCertificate":"@@DTW_DECRYPTER_CERT_B64@@","decrypterKeyPEM":"@@DTW_DECRYPTER_KEY_B64@@"}]}}`

func TestBootstrapFiles(t *testing.T) {
	params := bsParams()
	devices := "# fleet\r\n" + testsecret.Hostname() + "," + testsecret.Serial() + "\r\n\r\n"
	ps := &fakeParams{values: params}
	files, err := bootstrapFiles(context.Background(), ps, &fakeSecret{value: devices}, bsPrefix+"/", bsSecret, bsCAJSON, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(ps.asked) != 6 {
		t.Errorf("asked for %d parameters, want the 6 under the prefix: %v", len(ps.asked), ps.asked)
	}
	for _, n := range ps.asked {
		if !strings.HasPrefix(n, bsPrefix+"/") || strings.Contains(n, "//") {
			t.Errorf("parameter name %q is not under the prefix with one slash", n)
		}
	}

	// Each file has exactly one trailing newline and no carriage returns, whichever way it was stored.
	want := map[string]string{
		"root.crt":          params[bsPrefix+"/root-crt"],
		"intermediate.crt":  params[bsPrefix+"/intermediate-crt"],
		"webhook-chain.crt": params[bsPrefix+"/webhook-chain"],
		"webhook.key":       params[bsPrefix+"/webhook-key"],
		"devices.csv":       devices,
	}
	for name, raw := range want {
		got := string(files[name])
		exp := strings.TrimRight(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") + "\n"
		if got != exp {
			t.Errorf("%s: got %q, want %q", name, got, exp)
		}
		if strings.Contains(got, "\r") || strings.HasSuffix(got, "\n\n") {
			t.Errorf("%s keeps a carriage return or a blank last line", name)
		}
	}

	// ca.json is valid JSON with the decrypter in both provisioners and no placeholder left.
	var conf struct {
		Authority struct {
			Provisioners []struct{ DecrypterCertificate, DecrypterKeyPEM string }
		}
	}
	if err := json.Unmarshal(files["ca.json"], &conf); err != nil {
		t.Fatalf("ca.json is not JSON: %v", err)
	}
	if strings.Contains(string(files["ca.json"]), "@@") {
		t.Error("a placeholder is left in ca.json")
	}
	wantCert := base64.StdEncoding.EncodeToString([]byte(strings.TrimRight(params[bsPrefix+"/decrypter-crt"], "\n") + "\n"))
	wantKey := base64.StdEncoding.EncodeToString([]byte(strings.TrimRight(params[bsPrefix+"/decrypter-key"], "\n") + "\n"))
	if len(conf.Authority.Provisioners) != 2 {
		t.Fatalf("provisioners = %d", len(conf.Authority.Provisioners))
	}
	for _, p := range conf.Authority.Provisioners {
		if p.DecrypterCertificate != wantCert || p.DecrypterKeyPEM != wantKey {
			t.Errorf("decrypter not substituted as base64 of the cleaned PEM: %+v", p)
		}
	}
	// The decrypter is not written as separate files.
	for n := range files {
		if strings.Contains(n, "decrypter") {
			t.Errorf("unexpected file %s", n)
		}
	}
}

func TestBootstrapFilesRefuses(t *testing.T) {
	missing := bsParams()
	delete(missing, bsPrefix+"/decrypter-key")
	empty := bsParams()
	empty[bsPrefix+"/webhook-key"] = " \n"
	devices := testsecret.Hostname() + "," + testsecret.Serial()

	cases := []struct {
		name    string
		ps      *fakeParams
		sm      *fakeSecret
		prefix  string
		secret  string
		ca      string
		wantErr string
	}{
		{"a parameter is missing", &fakeParams{values: missing}, &fakeSecret{value: devices}, bsPrefix, bsSecret, bsCAJSON, "decrypter-key"},
		{"a parameter is empty", &fakeParams{values: empty}, &fakeSecret{value: devices}, bsPrefix, bsSecret, bsCAJSON, "webhook-key"},
		{"no prefix", &fakeParams{values: bsParams()}, &fakeSecret{value: devices}, "", bsSecret, bsCAJSON, "required"},
		{"no secret id", &fakeParams{values: bsParams()}, &fakeSecret{value: devices}, bsPrefix, "", bsCAJSON, "required"},
		{"CA_JSON without placeholders", &fakeParams{values: bsParams()}, &fakeSecret{value: devices}, bsPrefix, bsSecret, `{"a":1}`, "placeholders"},
		{"empty device list", &fakeParams{values: bsParams()}, &fakeSecret{value: "  \n"}, bsPrefix, bsSecret, bsCAJSON, "empty"},
		{"Parameter Store fails", &fakeParams{err: os.ErrPermission}, &fakeSecret{value: devices}, bsPrefix, bsSecret, bsCAJSON, "Parameter Store"},
		{"Secrets Manager fails", &fakeParams{values: bsParams()}, &fakeSecret{err: os.ErrPermission}, bsPrefix, bsSecret, bsCAJSON, "device list"},
		{"CA_JSON is not JSON", &fakeParams{values: bsParams()}, &fakeSecret{value: devices}, bsPrefix, bsSecret, "not json @@DTW_DECRYPTER_CERT_B64@@ @@DTW_DECRYPTER_KEY_B64@@", "JSON"},
	}
	for _, c := range cases {
		files, err := bootstrapFiles(context.Background(), c.ps, c.sm, c.prefix, c.secret, c.ca, false)
		if err == nil || !strings.Contains(err.Error(), c.wantErr) {
			t.Errorf("%s: err = %v, want it to mention %q", c.name, err, c.wantErr)
		}
		if files != nil {
			t.Errorf("%s: returned files with an error", c.name)
		}
	}
}

// The command writes the files with mode 0600 into the output directory and never prints a value.
func TestCmdBootstrap(t *testing.T) {
	params := bsParams()
	devices := testsecret.Hostname() + "," + testsecret.Serial() + "\n"
	orig := newAWSClients
	newAWSClients = func(context.Context) (paramAPI, secretAPI, error) {
		return &fakeParams{values: params}, &fakeSecret{value: devices}, nil
	}
	defer func() { newAWSClients = orig }()

	out := filepath.Join(t.TempDir(), "cfg")
	r := runCLI(t, "", map[string]string{"DTW_SSM_PREFIX": bsPrefix, "DTW_DEVICES_SECRET": bsSecret, "CA_JSON": bsCAJSON}, "bootstrap", "-out", out)
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.errOut)
	}
	for _, n := range []string{"ca.json", "devices.csv", "intermediate.crt", "root.crt", "webhook-chain.crt", "webhook.key"} {
		st, err := os.Stat(filepath.Join(out, n))
		if err != nil {
			t.Errorf("%s not written: %v", n, err)
			continue
		}
		if st.Mode().Perm() != 0o600 {
			t.Errorf("%s has mode %v, want 0600", n, st.Mode().Perm())
		}
	}
	for _, v := range params {
		for _, line := range strings.Split(strings.TrimSpace(v), "\n") {
			line = strings.TrimSpace(line)
			if len(line) > 20 && (strings.Contains(r.out, line) || strings.Contains(r.errOut, line)) {
				t.Errorf("the command printed part of a secret value")
			}
		}
	}
	if !strings.Contains(r.errOut, "wrote ca.json") {
		t.Errorf("no progress lines: %q", r.errOut)
	}

	// Without the required settings it is a usage error and writes nothing.
	dir2 := filepath.Join(t.TempDir(), "cfg2")
	r = runCLI(t, "", map[string]string{"CA_JSON": bsCAJSON}, "bootstrap", "-out", dir2)
	if r.code == 0 || !strings.Contains(r.errOut, "required") {
		t.Errorf("exit %d, %q; want an error naming the missing setting", r.code, r.errOut)
	}
	if _, err := os.Stat(dir2); err == nil {
		t.Error("wrote a directory despite the error")
	}
}

// With the device list in the datastore nothing is read from Secrets Manager and no devices.csv is written.
func TestBootstrapFilesFromStore(t *testing.T) {
	sm := &fakeSecret{err: os.ErrPermission} // any call would fail the test: the function has no permission on a device secret
	files, err := bootstrapFiles(context.Background(), &fakeParams{values: bsParams()}, sm, bsPrefix, "", bsCAJSON, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := files["devices.csv"]; ok {
		t.Error("devices.csv written in store mode")
	}
	for _, n := range []string{"ca.json", "intermediate.crt", "root.crt", "webhook-chain.crt", "webhook.key"} {
		if len(files[n]) == 0 {
			t.Errorf("%s missing", n)
		}
	}
	// A device secret named in store mode is a configuration mistake, not something to ignore.
	if _, err := bootstrapFiles(context.Background(), &fakeParams{values: bsParams()}, sm, bsPrefix, bsSecret, bsCAJSON, true); err == nil || !strings.Contains(err.Error(), "not both") {
		t.Errorf("err = %v, want a refusal naming both settings", err)
	}
}

func TestCmdBootstrapFromStore(t *testing.T) {
	orig := newAWSClients
	newAWSClients = func(context.Context) (paramAPI, secretAPI, error) {
		return &fakeParams{values: bsParams()}, &fakeSecret{err: os.ErrPermission}, nil
	}
	defer func() { newAWSClients = orig }()

	out := filepath.Join(t.TempDir(), "cfg")
	r := runCLI(t, "", map[string]string{"DTW_SSM_PREFIX": bsPrefix, "DTW_DEVICES_FROM_STORE": "1", "CA_JSON": bsCAJSON}, "bootstrap", "-out", out)
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.errOut)
	}
	if _, err := os.Stat(filepath.Join(out, "devices.csv")); err == nil {
		t.Error("devices.csv written")
	}
	// A value that is not a boolean is refused, not read as false (which would demand a device secret that does not exist).
	r = runCLI(t, "", map[string]string{"DTW_SSM_PREFIX": bsPrefix, "DTW_DEVICES_FROM_STORE": "yes please", "CA_JSON": bsCAJSON}, "bootstrap", "-out", filepath.Join(t.TempDir(), "x"))
	if r.code == 0 || !strings.Contains(r.errOut, "DTW_DEVICES_FROM_STORE") {
		t.Errorf("exit %d, %q", r.code, r.errOut)
	}
}
