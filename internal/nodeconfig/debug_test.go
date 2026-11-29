package nodeconfig

import "testing"

// ---- the debug stanza (v1.120, §16.2) ----

func TestParseReadsTheDebugStanza(t *testing.T) {
	cases := []struct {
		name, source, want string
	}{
		{"an image", `debug { image = "busybox:1.36" }`, "busybox:1.36"},
		{"a digest-pinned image",
			`debug { image = "busybox@sha256:` +
				`0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" }`,
			"busybox@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},
		// No default: a session names its own image, or is refused by name.
		{"an empty stanza", `debug {}`, ""},
		{"no stanza", `storage { allowed_host_paths = ["/srv"] }`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Parse("kanea.hcl", []byte(tc.source))
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if cfg.DebugImage != tc.want {
				t.Errorf("DebugImage = %q, want %q", cfg.DebugImage, tc.want)
			}
			// A stanza this version reads is not one it warns about.
			for _, name := range cfg.Ignored {
				if name == "debug" {
					t.Error("the debug stanza was reported as ignored")
				}
			}
		})
	}
}

// A default that cannot be an image is a startup error, not a refusal the
// first time someone needs a debug session.
func TestParseRefusesADebugStanzaItCannotUse(t *testing.T) {
	for name, source := range map[string]string{
		"a malformed image":    `debug { image = "Not An Image" }`,
		"an unknown attribute": `debug { default_image = "busybox:1.36" }`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse("kanea.hcl", []byte(source)); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}
