package auth

import (
	"cmp"
	"os"
	"slices"
	"strings"
)

const (
	accountEnvPrefix  = "S3_ACCOUNT_"
	bucketsEnvSuffix  = "_BUCKETS"
	readOnlyEnvSuffix = "_READONLY"
)

// Account represents an S3 credential pair and its bucket/write permissions.
type Account struct {
	Name            string
	AccessKeyID     string
	SecretAccessKey string
	Buckets         []string // empty = access to all buckets
	ReadOnly        bool
}

// LoadFromEnv loads accounts from the current process environment.
// Format:
//
//	S3_ACCOUNT_<NAME>=<access_key_id>:<secret_access_key>
//	S3_ACCOUNT_<NAME>_BUCKETS=bucket1,bucket2   (optional)
//	S3_ACCOUNT_<NAME>_READONLY=true             (optional)
func LoadFromEnv() []Account {
	return LoadFromEnviron(os.Environ())
}

// LoadFromEnviron parses accounts from an os.Environ-formatted slice and
// returns them sorted deterministically by account name.
func LoadFromEnviron(environ []string) []Account {
	envMap := make(map[string]string, len(environ))
	for _, entry := range environ {
		k, v, ok := strings.Cut(entry, "=")
		if !ok || !strings.HasPrefix(k, accountEnvPrefix) {
			continue
		}
		envMap[k] = v
	}

	var accounts []Account
	for key, value := range envMap {
		name := strings.TrimPrefix(key, accountEnvPrefix)
		if name == "" || strings.HasSuffix(name, bucketsEnvSuffix) || strings.HasSuffix(name, readOnlyEnvSuffix) {
			continue
		}

		accessKeyID, secretAccessKey, ok := strings.Cut(value, ":")
		if !ok || accessKeyID == "" || secretAccessKey == "" {
			continue
		}

		account := Account{
			Name:            name,
			AccessKeyID:     accessKeyID,
			SecretAccessKey: secretAccessKey,
		}

		if rawBuckets := envMap[accountEnvPrefix+name+bucketsEnvSuffix]; rawBuckets != "" {
			for b := range strings.SplitSeq(rawBuckets, ",") {
				if b = strings.TrimSpace(b); b != "" {
					account.Buckets = append(account.Buckets, b)
				}
			}
		}

		if strings.EqualFold(strings.TrimSpace(envMap[accountEnvPrefix+name+readOnlyEnvSuffix]), "true") {
			account.ReadOnly = true
		}

		accounts = append(accounts, account)
	}

	slices.SortFunc(accounts, func(a, b Account) int {
		return cmp.Compare(a.Name, b.Name)
	})

	return accounts
}

// CanAccessBucket reports whether the account is permitted to access bucket.
func (a *Account) CanAccessBucket(bucket string) bool {
	if len(a.Buckets) == 0 {
		return true
	}
	return slices.Contains(a.Buckets, bucket)
}

// CanWrite reports whether the account is allowed to perform mutating operations.
func (a *Account) CanWrite() bool {
	return !a.ReadOnly
}

func (a Account) clone() Account {
	cp := a
	if len(a.Buckets) > 0 {
		cp.Buckets = slices.Clone(a.Buckets)
	}
	return cp
}
