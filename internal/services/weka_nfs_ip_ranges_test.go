package services

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"

	"github.com/weka/weka-operator/internal/services/exec"
	"github.com/weka/weka-operator/pkg/util/podexec"
)

type podExec = podexec.Exec // the embedded field cannot be named Exec, a method of the interface

type ipRangeExec struct {
	podExec    // only ExecNamed is called
	currentIps []string
	cmds       []string
}

func (e *ipRangeExec) ExecNamed(_ context.Context, name string, cmd []string) (stdout, stderr bytes.Buffer, err error) {
	if name == "GetNfsInterfaceGroup" {
		err = json.NewEncoder(&stdout).Encode([]NfsInterfaceGroup{{Ips: e.currentIps}})
		return
	}
	e.cmds = append(e.cmds, strings.Join(cmd, " "))
	return
}

type ipRangeExecService struct {
	exec.ExecService
	e *ipRangeExec
}

func (s ipRangeExecService) GetExecutorWithTimeout(context.Context, *weka.WekaContainer, *time.Duration) (podexec.Exec, error) {
	return s.e, nil
}

func TestEnsureNfsIpRangesCommands(t *testing.T) {
	const add = "wekaauthcli nfs interface-group ip-range add ig "
	const del = "weka nfs interface-group ip-range remove ig "
	ips := func(s ...string) []string { return s }
	cases := []struct {
		name    string
		current []string
		target  []string
		want    []string
	}{
		{"empty to range", nil, ips("10.0.0.1-10.0.0.3"), ips(add + "10.0.0.1-3")},
		{"single ip", nil, ips("10.0.0.7"), ips(add + "10.0.0.7")},
		{"grow", ips("10.0.0.1", "10.0.0.2"), ips("10.0.0.1-4"), ips(add + "10.0.0.3-4")},
		{"shrink", ips("10.0.0.1", "10.0.0.2", "10.0.0.3", "10.0.0.4"), ips("10.0.0.2-3"),
			ips(del+"10.0.0.1 -f", del+"10.0.0.4 -f")},
		{"replace", ips("10.0.0.1", "10.0.0.2"), ips("10.0.0.5-6"),
			ips(add+"10.0.0.5-6", del+"10.0.0.1-2 -f")},
		{"adjacent targets merge", nil, ips("10.0.0.4-6", "10.0.0.1-3"), ips(add + "10.0.0.1-6")},
		{"overlap already present", ips("10.0.0.2", "10.0.0.3"), ips("10.0.0.1-3", "10.0.0.2-5"),
			ips(add+"10.0.0.1", add+"10.0.0.4-5")},
		{"gaps", nil, ips("10.0.0.1", "10.0.0.3-4", "10.0.1.1"),
			ips(add+"10.0.0.1", add+"10.0.0.3-4", add+"10.0.1.1")},
		{"short form", nil, ips("10.0.0.254-255"), ips(add + "10.0.0.254-255")},
		{"ipv6", ips("2001:db8::1"), ips("2001:db8::1-2001:db8::3"), ips(add + "2001:db8::2-2001:db8::3")},
		{"ipv4 and ipv6", nil, ips("2001:db8::1-2001:db8::2", "10.0.0.1-2"),
			ips(add+"10.0.0.1-2", add+"2001:db8::1-2001:db8::2")},
		{"target empty", ips("10.0.0.1", "10.0.0.2", "10.0.0.9"), nil,
			ips(del+"10.0.0.1-2 -f", del+"10.0.0.9 -f")},
		{"crosses a /24", nil, ips("10.0.0.254-10.0.1.1"), ips(add + "10.0.0.254-10.0.1.1")},
		{"overlapping targets merge", nil, ips("10.0.0.1-3", "10.0.0.2-4"), ips(add + "10.0.0.1-4")},
		{"whole ipv4 space", nil, ips("0.0.0.0-255.255.255.255"), ips(add + "0.0.0.0-255.255.255.255")},
		{"whole ipv4 space minus current", ips("10.0.0.1"), ips("0.0.0.0-255.255.255.255"),
			ips(add+"0.0.0.0-10.0.0.0", add+"10.0.0.2-255.255.255.255")},
		{"already equal", ips("10.0.0.1", "10.0.0.2"), ips("10.0.0.1-2"), nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := &ipRangeExec{currentIps: tc.current}
			svc := &CliWekaService{execService: ipRangeExecService{e: e}}
			if err := svc.EnsureNfsIpRanges(context.Background(), "ig", tc.target); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(e.cmds, tc.want) {
				t.Fatalf("got %q\nwant %q", e.cmds, tc.want)
			}
		})
	}
}
