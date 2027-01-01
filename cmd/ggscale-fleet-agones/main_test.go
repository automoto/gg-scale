package main

import (
	"bytes"
	"flag"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/klog/v2"
)

// The supervisor logs the last stderr lines of the plugin. The Kubernetes
// client logs through klog, which at a high verbosity prints answers of the
// cluster. After silenceClientLogs klog prints nothing at any verbosity.
func TestSilenceClientLogs_should_print_nothing_at_the_highest_verbosity(t *testing.T) {
	fs := flag.NewFlagSet("klog", flag.ContinueOnError)
	klog.InitFlags(fs)
	require.NoError(t, fs.Set("v", "10"))
	require.NoError(t, fs.Set("logtostderr", "false"))
	require.NoError(t, fs.Set("alsologtostderr", "false"))
	require.NoError(t, fs.Set("stderrthreshold", "FATAL"))
	var out bytes.Buffer
	klog.SetOutput(&out)
	klog.V(9).Info("before")
	klog.Flush()
	require.Contains(t, out.String(), "before", "the test cannot see klog output")
	out.Reset()

	silenceClientLogs()
	klog.V(9).Info("after")
	klog.Error("after")
	klog.Warning("after")
	klog.Background().Info("after")
	klog.Flush()

	assert.Empty(t, out.String())
}
