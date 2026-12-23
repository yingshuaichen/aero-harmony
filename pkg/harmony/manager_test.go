package harmony

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/yingshuaichen/aero-harmony/pkg/protocol"
)

type fakeManagerRunner struct {
	mu           sync.Mutex
	layoutJSON   string
	commands     []string
	listTargets  string
	lsOut        string
	hilogOut     string
}

func (f *fakeManagerRunner) Run(_ context.Context, args ...string) ([]byte, error) {
	joined := strings.Join(args, " ")
	f.mu.Lock()
	f.commands = append(f.commands, joined)
	layout := f.layoutJSON
	f.mu.Unlock()

	switch {
	case joined == "list targets -v":
		return []byte(f.listTargets), nil
	case strings.Contains(joined, "param get"):
		return []byte("const.product.brand = HUAWEI\nconst.product.model = Mate 70 Pro\nconst.ohos.apiversion = 14\nconst.ohos.fullname = OpenHarmony-5.0.1.115\n"), nil
	case strings.Contains(joined, "hidumper -s RenderService -a screen"):
		return []byte("Physical resolution: 1260x2720\n"), nil
	case strings.Contains(joined, "hidumper -s 3302"):
		return []byte("capacity: 88\ntemperature: 315\n"), nil
	case strings.Contains(joined, "uitest dumpLayout"):
		return []byte("DumpLayout saved successfully\n"), nil
	case strings.Contains(joined, "file recv "):
		return nil, errors.New("use cat fallback in unit test")
	case strings.Contains(joined, "cat /data/local/tmp/aerotest_layout_"):
		return []byte(layout), nil
	case strings.Contains(joined, "ls -la"):
		return []byte(f.lsOut), nil
	case strings.Contains(joined, "hilog -x"):
		return []byte(f.hilogOut), nil
	default:
		return []byte("OK\n"), nil
	}
}

func (f *fakeManagerRunner) StartStream(_ context.Context, _ ...string) (io.ReadWriteCloser, error) {
	return nil, errors.New("not implemented")
}

func TestManager_DumpUI_TapRefAndStaleSnapshotGuard(t *testing.T) {
	layout1 := `{"attributes":{"type":"root","bundleName":"com.example.shop","pagePath":"pages/Home","bounds":"[0,0][1260,2720]"},"children":[{"attributes":{"type":"Button","id":"btn_buy","text":"立即购买","clickable":"true","enabled":"true","bounds":"[100,2000][1160,2140]"}}]}`
	layout2 := `{"attributes":{"type":"root","bundleName":"com.ohos.permissionmanager","bounds":"[0,0][1260,2720]"},"children":[{"attributes":{"type":"Button","id":"btn_allow","text":"仅使用期间允许","clickable":"true","enabled":"true","bounds":"[600,1500][1100,1620]"}}]}`

	runner := &fakeManagerRunner{
		listTargets: "HM_NEXT_001\tUSB\tConnected\tlocalhost\tdevice\n",
		layoutJSON:  layout1,
		lsOut:       "total 16\ndrwxr-xr-x 2 shell shell 4096 2026-12-23 12:00 Download\n-rw-r--r-- 1 shell shell 1024 2026-12-23 12:01 mock.json\n",
		hilogOut:    "12-23 12:00:01.000 100 100 I MyTag: hello\n12-23 12:00:02.000 100 100 E MyTag: boom\n",
	}
	mgr := NewManager(ManagerConfig{Client: NewClientWithRunner(runner)})
	ctx := context.Background()

	tree, err := mgr.DumpUI(ctx, "")
	if err != nil {
		t.Fatalf("DumpUI: %v", err)
	}
	if tree.Serial != "HM_NEXT_001" {
		t.Fatalf("expected auto-resolved serial HM_NEXT_001, got %q", tree.Serial)
	}
	if tree.SnapshotID == "" || len(tree.CompactElements) != 1 {
		t.Fatalf("expected 1 compact element and non-empty snapshotId, got snap=%q els=%d", tree.SnapshotID, len(tree.CompactElements))
	}
	if tree.CompactElements[0].Ref != "#E1" || tree.CompactElements[0].CenterX != 630 || tree.CompactElements[0].CenterY != 2070 {
		t.Fatalf("unexpected #E1 compact element: %+v", tree.CompactElements[0])
	}

	// Matching snapshotId succeeds
	el, err := mgr.TapRef(ctx, "", "#E1", tree.SnapshotID)
	if err != nil || el.Text != "立即购买" {
		t.Fatalf("TapRef with matching snapshot failed: el=%+v err=%v", el, err)
	}

	// Sudden OS permission popup changes screen -> STALE_SNAPSHOT must abort click!
	runner.mu.Lock()
	runner.layoutJSON = layout2
	runner.mu.Unlock()

	if _, err := mgr.TapRef(ctx, "", "#E1", tree.SnapshotID); !errors.Is(err, protocol.ErrStaleSnapshot) {
		t.Fatalf("expected ErrStaleSnapshot on screen change, got %v", err)
	}

	// File list & filtered hilog
	files, err := mgr.ListFiles(ctx, "", "/data/local/tmp")
	if err != nil || len(files) != 2 || !files[0].IsDir || files[0].Name != "Download" {
		t.Fatalf("unexpected ListFiles: %+v err=%v", files, err)
	}
	logs, err := mgr.DumpLogs(ctx, "", 10, "boom")
	if err != nil || len(logs) != 1 || !strings.Contains(logs[0], "boom") {
		t.Fatalf("unexpected filtered DumpLogs: %+v err=%v", logs, err)
	}
}
