package main

import (
	"reflect"
	"sort"
	"strings"
	"testing"
)

// A key that names a password, a token, a key or a secret is masked by default:
// an agent reading a workload's environment must not be handed credentials it
// did not ask to see. Ordinary configuration comes through.
func TestSecretLookingKeysAreMaskedByDefault(t *testing.T) {
	for _, k := range []string{"APP_DB_PASSWORD", "AMQP_PASSWORD", "MONGODB_PWD", "GITHUB_TOKEN", "API_KEY", "AWS_SECRET_ACCESS_KEY", "OAUTH_CLIENT_SECRET", "BASIC_AUTH"} {
		if !looksSecret(k) {
			t.Errorf("%s should be masked", k)
		}
	}
	for _, k := range []string{"APP_DB_HOST", "PORT", "LOG_LEVEL", "DISPLAY_TIMEZONE", "APP_MONGODB_LOGIN"} {
		if looksSecret(k) {
			t.Errorf("%s is plain configuration and must come through", k)
		}
	}
}

func TestStatusWordsAreTheThreeAnAgentBranchesOn(t *testing.T) {
	if statusWord(stOK) != "ok" || statusWord(stWarn) != "warn" || statusWord(stFail) != "fail" {
		t.Fatal("status words drifted")
	}
}

// A secret the variable's name does not announce is masked by its shape, and
// what an agent debugs with (the host, the database, a plain setting) stays.
func TestASecretIsMaskedByItsShapeToo(t *testing.T) {
	// Put together here: nothing shaped like a live credential is written in
	// this file for a scanner to find.
	part := strings.Repeat("a1B2", 6)
	signed := "eyJ" + part + "." + "eyJ" + part + "." + part
	issued := "ghp" + "_" + part + part
	cloud := "AKIA" + strings.Repeat("Q7", 8)
	pem := "-----BEGIN RSA " + "PRIVATE KEY-----\nMIIE\n-----END RSA " + "PRIVATE KEY-----"
	for in, want := range map[string]string{
		"postgres://app:s3cr3t@db.shop.svc:5432/orders?sslmode=disable": "postgres://app:***@db.shop.svc:5432/orders?sslmode=disable",
		"mongodb+srv://app:p%40ss@cluster0.example.net/shop":            "mongodb+srv://app:***@cluster0.example.net/shop",
		"redis://:hunter2@cache:6379/0":                                 "redis://:***@cache:6379/0",
		"amqp://guest:guest@mq:5672/":                                   "amqp://guest:***@mq:5672/",
		pem:                                                             "***",
		signed:                                                          "***",
		issued:                                                          "***",
		cloud:                                                           "***",
	} {
		if got, was := secretInValue(in); !was || got != want {
			t.Errorf("%q came out as %q (masked=%v), want %q", in, got, was, want)
		}
	}
	for _, plain := range []string{
		"postgres://db.shop.svc:5432/orders", "http://orders-svc:8080/api", "https://user@example.net/path", "http://orders-svc:8080/users/a@b.example",
		"info", "8080", "eyJ", "sketch", "sk-SK", "/var/run/secrets", "host:5432", "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----", "",
	} {
		if got, was := secretInValue(plain); was || got != plain {
			t.Errorf("%q is plain configuration and came out as %q (masked=%v)", plain, got, was)
		}
	}
}

// What the model asks changes nothing by itself: the values are in the clear
// only when the person started the server so. An empty value has nothing to
// hide, and saying it is masked would hide that it is empty.
func TestTheEnvironmentIsMaskedUnlessShownInTheClear(t *testing.T) {
	vars := []string{"APP_DB_PASSWORD=s3cr3t", "DATABASE_URL=postgres://app:s3cr3t@db:5432/orders", "LOG_LEVEL=info", "EMPTY_TOKEN=", "no-equals-sign"}
	got, masked := maskedEnv(vars, false)
	sort.Strings(masked)
	want := map[string]string{"APP_DB_PASSWORD": "***", "DATABASE_URL": "postgres://app:***@db:5432/orders", "LOG_LEVEL": "info", "EMPTY_TOKEN": ""}
	if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(masked, []string{"APP_DB_PASSWORD", "DATABASE_URL"}) {
		t.Errorf("masked: %v, names %v", got, masked)
	}
	got, masked = maskedEnv(vars, true)
	if got["APP_DB_PASSWORD"] != "s3cr3t" || got["DATABASE_URL"] != "postgres://app:s3cr3t@db:5432/orders" || len(masked) != 0 {
		t.Errorf("in the clear: %v, names %v", got, masked)
	}
}
