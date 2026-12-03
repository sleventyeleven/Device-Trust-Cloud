package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
)

// bootstrap prepares the configuration a step-ca + webhook container needs when it cannot be handed to it as files:
// a Lambda function has a writable /tmp and 4 KB of environment variables, nothing more. It reads the certificates and
// the two software keys from Parameter Store (written by scripts/pki.sh) and the device list from Secrets Manager,
// puts the SCEP decrypter into step-ca's ca.json in place of the two placeholders modules/stepca_kms_config leaves
// there, and writes everything to a directory with mode 0600. Nothing is printed except file names and sizes.

const (
	// These are the placeholders modules/stepca_kms_config puts in ca.json.
	decrypterCertPlaceholder = "@@DTW_DECRYPTER_CERT_B64@@"
	decrypterKeyPlaceholder  = "@@DTW_DECRYPTER_KEY_B64@@"

	bootstrapTimeout = 20 * time.Second
)

// Parameter Store names (under the prefix) and, where they are written out as a file, the file name. The decrypter
// certificate and key only go into ca.json.
var bootstrapParams = []struct{ name, file string }{
	{"root-crt", "root.crt"},
	{"intermediate-crt", "intermediate.crt"},
	{"webhook-chain", "webhook-chain.crt"},
	{"webhook-key", "webhook.key"},
	{"decrypter-crt", ""},
	{"decrypter-key", ""},
}

type paramAPI interface {
	GetParameters(ctx context.Context, in *ssm.GetParametersInput, opts ...func(*ssm.Options)) (*ssm.GetParametersOutput, error)
}

type secretAPI interface {
	GetSecretValue(ctx context.Context, in *secretsmanager.GetSecretValueInput, opts ...func(*secretsmanager.Options)) (*secretsmanager.GetSecretValueOutput, error)
}

// newAWSClients is replaced in tests.
var newAWSClients = func(ctx context.Context) (paramAPI, secretAPI, error) {
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("load AWS configuration: %w", err)
	}
	return ssm.NewFromConfig(cfg), secretsmanager.NewFromConfig(cfg), nil
}

// clean leaves exactly one newline at the end, whichever way a value was stored. Parameter Store keeps a PEM's trailing
// newline and step-ca refuses a PEM with a blank line after its END marker ("trailing data"), in which case it starts
// with no SCEP provisioners.
func clean(s string) string {
	return strings.TrimRight(strings.ReplaceAll(s, "\r\n", "\n"), "\r\n") + "\n"
}

// bootstrapFiles returns the files to write, by name.
func bootstrapFiles(ctx context.Context, ps paramAPI, sm secretAPI, prefix, secretID, caJSON string, fromStore bool) (map[string][]byte, error) {
	switch {
	case prefix == "":
		return nil, fmt.Errorf("-ssm-prefix is required")
	case fromStore && secretID != "":
		return nil, fmt.Errorf("choose one device list: -devices-secret (DTW_DEVICES_SECRET) or -devices-from-store (DTW_DEVICES_FROM_STORE), not both")
	case !fromStore && secretID == "":
		return nil, fmt.Errorf("-devices-secret (DTW_DEVICES_SECRET) is required, or -devices-from-store (DTW_DEVICES_FROM_STORE) when the devices are in the datastore")
	}
	if !strings.Contains(caJSON, decrypterCertPlaceholder) || !strings.Contains(caJSON, decrypterKeyPlaceholder) {
		return nil, fmt.Errorf("the step-ca configuration does not contain the two decrypter placeholders")
	}
	prefix = strings.TrimRight(prefix, "/")

	names := make([]string, len(bootstrapParams))
	for i, p := range bootstrapParams {
		names[i] = prefix + "/" + p.name
	}
	out, err := ps.GetParameters(ctx, &ssm.GetParametersInput{Names: names, WithDecryption: aws.Bool(true)})
	if err != nil {
		return nil, fmt.Errorf("read Parameter Store: %w", err)
	}
	got := map[string]string{}
	for _, p := range out.Parameters {
		got[aws.ToString(p.Name)] = aws.ToString(p.Value)
	}
	var missing []string
	for _, n := range names {
		if strings.TrimSpace(got[n]) == "" {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return nil, fmt.Errorf("missing or empty in Parameter Store (has scripts/pki.sh init run?): %s", strings.Join(missing, ", "))
	}

	// With the device list in the datastore there is no secret to read and no devices.csv to write: the webhook reads
	// the list from the table, so this function needs no Secrets Manager permission at all.
	var devices string
	if !fromStore {
		sec, err := sm.GetSecretValue(ctx, &secretsmanager.GetSecretValueInput{SecretId: aws.String(secretID)})
		if err != nil {
			return nil, fmt.Errorf("read the device list secret: %w", err)
		}
		devices = aws.ToString(sec.SecretString)
		if strings.TrimSpace(devices) == "" {
			return nil, fmt.Errorf("the device list secret is empty")
		}
	}

	files := map[string][]byte{}
	for i, p := range bootstrapParams {
		if p.file != "" {
			files[p.file] = []byte(clean(got[names[i]]))
		}
	}
	if !fromStore {
		files["devices.csv"] = []byte(clean(devices))
	}

	enc := func(name string) string {
		return base64.StdEncoding.EncodeToString([]byte(clean(got[prefix+"/"+name])))
	}
	conf := strings.ReplaceAll(caJSON, decrypterCertPlaceholder, enc("decrypter-crt"))
	conf = strings.ReplaceAll(conf, decrypterKeyPlaceholder, enc("decrypter-key"))
	if !json.Valid([]byte(conf)) {
		return nil, fmt.Errorf("the step-ca configuration is not valid JSON after the decrypter was put in")
	}
	files["ca.json"] = []byte(clean(conf))
	return files, nil
}

func cmdBootstrap(args []string, e env) error {
	var envErr error
	fs := newFlags("bootstrap", e)
	fromStore := fs.Bool("devices-from-store", envBool(e, "DTW_DEVICES_FROM_STORE", &envErr), "the device list is in the datastore (serve -devices-from-store): read no device secret and write no devices.csv (env DTW_DEVICES_FROM_STORE)")
	prefix := fs.String("ssm-prefix", e.getenv("DTW_SSM_PREFIX"), "Parameter Store prefix that scripts/pki.sh wrote the certificates and keys under (env DTW_SSM_PREFIX)")
	secret := fs.String("devices-secret", e.getenv("DTW_DEVICES_SECRET"), "Secrets Manager secret (name or ARN) holding the device list (env DTW_DEVICES_SECRET)")
	out := fs.String("out", "/tmp/cfg", "directory to write the files to (mode 0600)")
	caEnv := fs.String("ca-json-env", "CA_JSON", "name of the environment variable holding step-ca's ca.json with the two decrypter placeholders")
	if err := parse(fs, args); err != nil {
		return err
	}
	if envErr != nil {
		return usageErr(e, "%v", envErr)
	}

	ctx, cancel := context.WithTimeout(context.Background(), bootstrapTimeout)
	defer cancel()
	ps, sm, err := newAWSClients(ctx)
	if err != nil {
		return err
	}
	files, err := bootstrapFiles(ctx, ps, sm, *prefix, *secret, e.getenv(*caEnv), *fromStore)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(*out, 0o700); err != nil {
		return err
	}
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(*out, n), files[n], 0o600); err != nil {
			return err
		}
		fmt.Fprintf(e.stderr, "bootstrap: wrote %s (%d bytes)\n", n, len(files[n]))
	}
	return nil
}
