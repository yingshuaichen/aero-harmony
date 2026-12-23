package protocol

import "testing"

func TestValidateHarmonyHelpers(t *testing.T) {
	if err := ValidatePackageName("com.example.harmony.demo"); err != nil {
		t.Fatalf("expected valid bundle name, got %v", err)
	}
	if err := ValidatePackageName("bad;rm -rf /"); err == nil {
		t.Fatal("expected shell injection bundle name to fail")
	}
	toks, err := ValidateLogcatFilterSpec("MyTag:E *:W")
	if err != nil || len(toks) != 2 {
		t.Fatalf("expected 2 valid filter tokens, got %v err=%v", toks, err)
	}
	if _, err := ValidateLogcatFilterSpec("-f /etc/passwd"); err == nil {
		t.Fatal("expected option flag filterSpec to fail")
	}
	if err := ValidateWebViewSocketNameForPlatform(PlatformHarmonyOS, "webview_devtools_remote_9912"); err != nil {
		t.Fatalf("expected valid ArkWeb socket, got %v", err)
	}
	if err := ValidateWebViewSocketNameForPlatform(PlatformHarmonyOS, "../escape"); err == nil {
		t.Fatal("expected path traversal socket to fail")
	}
	if err := ValidateCDPMethod("DOM.getDocument"); err != nil {
		t.Fatalf("expected valid CDP method, got %v", err)
	}
	if err := ValidateCDPMethod("badMethod"); err == nil {
		t.Fatal("expected invalid CDP method to fail")
	}
}
