package logfile

import (
	"fmt"
	"testing"
	"time"
)

// TestThrottleLogsOncePerSignature 同一错误连打 20 次只落 1 条；签名变化立刻落新条。
func TestThrottleLogsOncePerSignature(t *testing.T) {
	th := NewThrottle(10 * time.Minute)
	lines := 0
	logErr := func(msg string) {
		if th.Allow(ErrorSignature(msg)) {
			lines++
		}
	}

	// 同一故障（NAS 离线），每次 IP/端口/耗时数字不同
	for i := 0; i < 20; i++ {
		msg := fmt.Sprintf("dial tcp 192.168.1.%d:5005: connect: no route to host (cost %dms)", i, i*7)
		logErr(msg)
	}
	if lines != 1 {
		t.Fatalf("同一错误连打 20 次应只落 1 条，实际 %d 条", lines)
	}
	if sigA, sigB := ErrorSignature("dial tcp 192.168.1.5:5005: connect: no route to host"),
		ErrorSignature("dial tcp 10.0.0.9:8443: connect: no route to host"); sigA != sigB {
		t.Fatalf("只差数字的同类错误应同一签名：%s != %s", sigA, sigB)
	}

	// 换了故障（首行文字变了）立刻放行
	logErr("PROPFIND https://nas.local/sync/: 401 Unauthorized")
	if lines != 2 {
		t.Fatalf("签名变化后应立刻落新条，实际共 %d 条", lines)
	}
	// 新故障同样被节流
	for i := 0; i < 5; i++ {
		logErr("PROPFIND https://nas.local/sync/: 401 Unauthorized")
	}
	if lines != 2 {
		t.Fatalf("新故障重复出现应被节流，实际共 %d 条", lines)
	}
}

// TestThrottleResetAndForget 成功后清状态，下次出错立刻可记。
func TestThrottleResetAndForget(t *testing.T) {
	th := NewThrottle(10 * time.Minute)
	if !th.Allow("a") || th.Allow("a") {
		t.Fatal("同 key 窗口内应只放行一次")
	}
	th.Reset()
	if !th.Allow("a") {
		t.Fatal("Reset 后应立刻放行")
	}
	if !th.Allow("b") || th.Allow("b") {
		t.Fatal("不同 key 互不影响、同 key 仍应节流")
	}
	th.Forget("b")
	if !th.Allow("b") {
		t.Fatal("Forget 后应立刻放行")
	}
}
