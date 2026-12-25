package docker

import (
	"context"
	"fmt"
	"os"

	"github.com/docker/cli/cli/command"
	"github.com/docker/cli/cli/command/commands"
	"github.com/docker/cli/cli/flags"
	mobyclient "github.com/moby/moby/client"
	. "github.com/onsi/ginkgo/v2"
	"github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
)

var cli *command.DockerCli

func init() {
	if err := initCli(); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "init docker cli failed: %s\n", err)
		os.Exit(1)
	}

	if _, err := cli.Client().ServerVersion(context.Background(), mobyclient.ServerVersionOptions{}); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "connect to docker server failed: %s\n", err)
		os.Exit(1)
	}
}

func initCli() error {
	cliOpts := []command.CLIOption{
		command.WithOutputStream(GinkgoWriter),
		command.WithErrorStream(GinkgoWriter),
	}

	logrus.SetOutput(GinkgoWriter)

	newCli, err := command.NewDockerCli(cliOpts...)
	if err != nil {
		return err
	}

	opts := flags.NewClientOptions()
	if err := newCli.Initialize(opts); err != nil {
		return err
	}

	cli = newCli

	return nil
}

func lookupCliCommand(c command.Cli, name string) (*cobra.Command, error) {
	root := &cobra.Command{Use: "docker"}
	commands.AddCommands(root, c)
	for _, cmd := range root.Commands() {
		if cmd.Name() == name {
			root.RemoveCommand(cmd)
			return cmd, nil
		}
	}
	return nil, fmt.Errorf("docker CLI command %q not found", name)
}

func CliRmi(ctx context.Context, args ...string) error {
	cmd, err := lookupCliCommand(cli, "rmi")
	if err != nil {
		return err
	}
	return cmdExecute(ctx, cmd, args)
}

func cmdExecute(ctx context.Context, cmd *cobra.Command, args []string) error {
	cmd.SilenceErrors = true
	cmd.SilenceUsage = true
	cmd.SetArgs(args)
	cmd.SetContext(ctx)
	return cmd.Execute()
}
