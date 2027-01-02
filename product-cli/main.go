/*
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	cliversion "github.com/openshift/hypershift/cmd/version"
	"github.com/openshift/hypershift/product-cli/cmd/create"
	"github.com/openshift/hypershift/product-cli/cmd/destroy"
	"github.com/openshift/hypershift/product-cli/cmd/plugin"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"github.com/go-logr/logr"
	"github.com/spf13/cobra"
	"go.uber.org/zap/zapcore"
)

func newLogger(extraOpts ...zap.Opts) logr.Logger {
	opts := []zap.Opts{zap.JSONEncoder(func(o *zapcore.EncoderConfig) {
		o.EncodeTime = zapcore.RFC3339TimeEncoder
	})}
	opts = append(opts, extraOpts...)
	return zap.New(opts...)
}

func main() {
	ctrl.SetLogger(newLogger())

	cmd := &cobra.Command{
		Use: "hcp",
		Long: "hcp manages the lifecycle of HostedClusters.\n\n" +
			"Commands that are not built in are run as plugins: \"hcp <name>\" executes an\n" +
			"\"" + plugin.Prefix + "<name>\" binary found next to hcp or in $PATH (for example hcp-from-hub).",
		SilenceUsage:     true,
		TraverseChildren: true,

		Run: func(cmd *cobra.Command, args []string) {
			_ = cmd.Help()
			os.Exit(1)
		},
	}

	ctx, cancel := context.WithCancel(context.Background())

	defer cancel()

	// Install the SIGINT handler before plugin dispatch: once a plugin runs it
	// owns the terminal and handles its own signals through the shared console
	// (on Windows it runs as a child process, since the process cannot be
	// replaced there), and hcp must survive Ctrl+C while it waits for the
	// plugin's exit status instead of exiting and leaving the child running
	// detached. The "Aborted" handler below is only started for built-in
	// commands; while a plugin runs, nobody reads the channel, so hcp stays
	// put and the plugin decides what Ctrl+C does.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT)

	cmd.AddCommand(create.NewCommand())
	cmd.AddCommand(destroy.NewCommand())
	cmd.AddCommand(cliversion.NewVersionCommand())

	// Commands that are not built in are dispatched to hcp-<name> plugin
	// executables, for example "hcp from-hub" runs hcp-from-hub. Resolution
	// errors (an invalid plugin name) are reported here too; only a plugin
	// that is simply missing falls through to cobra's unknown-command error.
	if found, err := plugin.HandleCommand(cmd, plugin.NewDefaultHandler(), os.Args[1:]); found || err != nil {
		if err != nil {
			if found {
				_, _ = fmt.Fprintf(os.Stderr, "failed to run plugin %q: %v\n", plugin.Prefix+os.Args[1], err)
			} else {
				_, _ = fmt.Fprintf(os.Stderr, "%v\n", err)
			}
			os.Exit(1)
		}
		return
	}

	go func() {
		<-sigs
		_, _ = fmt.Fprintln(os.Stderr, "\nAborted...")
		cancel()
	}()

	if err := cmd.ExecuteContext(ctx); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}
}
