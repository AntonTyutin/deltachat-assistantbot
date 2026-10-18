package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"assistantbot/internal/adminapi"
	"assistantbot/internal/config"
	"assistantbot/internal/deltachat"
)

func newListChatsCommand(ctx context.Context) *cobra.Command {
	var adminAddr string
	var output string
	cmd := &cobra.Command{
		Use:   "list-chats",
		Short: "List chats of the running bot (id, type, name)",
		Long:  "List chats of the running bot through its admin API. Run it where the admin API address is reachable (in Docker: inside the bot container).",
		RunE: func(cmd *cobra.Command, args []string) error {
			if output != "table" && output != "json" {
				return fmt.Errorf("--output must be table or json")
			}
			chats, err := adminapi.NewClient(adminAddr).ListChats(ctx)
			if err != nil {
				return err
			}
			return printChats(cmd.OutOrStdout(), chats, output)
		},
	}
	cmd.Flags().StringVar(&adminAddr, "admin-addr", config.AdminAddr(), "Admin API address (default from ASSISTANT_BOT_ADMIN_ADDR)")
	cmd.Flags().StringVarP(&output, "output", "o", "table", "Output format: table or json")
	return cmd
}

func printChats(w io.Writer, chats []deltachat.ChatInfo, output string) error {
	if output == "json" {
		if chats == nil {
			chats = []deltachat.ChatInfo{}
		}
		encoder := json.NewEncoder(w)
		encoder.SetIndent("", "  ")
		return encoder.Encode(chats)
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tTYPE\tNAME")
	for _, chat := range chats {
		name := chat.Name
		if chat.Archived {
			name += " (archived)"
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\n", chat.ID, chat.Type, name)
	}
	return tw.Flush()
}
