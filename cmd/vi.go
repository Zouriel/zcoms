package cmd

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Zouriel/zcoms/internal/comms/viber"
	"github.com/spf13/cobra"
)

// resolveVI turns a recipient into what the daemon takes: a phone number or
// a Viber MID becomes an address here, while a contact or group name is passed
// through for the daemon to resolve (it owns the contacts directory and the
// group registry).
func resolveVI(to string) (string, error) {
	to = strings.TrimSpace(to)
	if to == "" {
		return "", fmt.Errorf("a recipient (number, viber id, contact or group name) is required")
	}
	if viber.LooksLikeAddress(to) {
		return viber.Recipient(to), nil
	}
	return to, nil
}

func init() {
	viCommand := &cobra.Command{
		Use:   "vi",
		Short: "Viber (in-process RCS client, via the comms daemon)",
		Long: "Viber counterparts to the core Telegram commands. Viber runs\n" +
			"in-process (a full RCS protocol client) inside the comms daemon,\n" +
			"paired to your personal account by QR — the same linked-device\n" +
			"model as WhatsApp. Recipients accept a phone number, a Viber MID,\n" +
			"or a contact name. The daemon must be running.",
	}

	statusCommand := &cobra.Command{
		Use:   "status",
		Short: "Report Viber connection state (from the daemon's connectors)",
		RunE: func(cmd *cobra.Command, args []string) error {
			c, ok := daemonClient()
			if !ok {
				fmt.Println("Viber: daemon offline — start it (zc init agent / the systemd service)")
				return nil
			}
			conns, err := c.Connectors()
			if err != nil {
				return err
			}
			for _, conn := range conns {
				if conn.Transport == "viber" {
					line := conn.State
					if conn.Detail != "" {
						line += " (" + conn.Detail + ")"
					}
					fmt.Printf("Viber: %s\n", line)
					if conn.State == "action_required" {
						fmt.Println("Pair it on the console Connectors page (scan the QR).")
					}
					return nil
				}
			}
			fmt.Println("Viber: not registered on the daemon")
			return nil
		},
	}

	loginCommand := &cobra.Command{
		Use:   "login",
		Short: "How to pair Viber (QR is on the console Connectors page)",
		RunE: func(cmd *cobra.Command, args []string) error {
			fmt.Println("Viber pairing is the in-process RCS QR, shown in the console:")
			fmt.Println("  open the console → Connectors → Viber → Pair, then scan the QR")
			fmt.Println("  (Viber app → Settings → Linked devices / QR pairing on your phone).")
			fmt.Println("Check state any time with: zc vi status")
			return nil
		},
	}

	sendCommand := &cobra.Command{
		Use:   "send <number|mid|contact|group> <message>",
		Short: "Send a Viber message",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, ok := daemonClient()
			if !ok {
				return fmt.Errorf("the comms daemon isn't running")
			}
			addr, err := resolveVI(args[0])
			if err != nil {
				return err
			}
			resp, err := c.SendOn("viber", addr, strings.Join(args[1:], " "))
			if err != nil {
				return err
			}
			if resp.Address != "" {
				addr = resp.Address
			}
			fmt.Printf("Message sent ✅ (%s)\n", addr)
			return nil
		},
	}

	sendFileCommand := &cobra.Command{
		Use:   "send-file <number|mid|contact> <path> [caption]",
		Short: "Send a file on Viber",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, ok := daemonClient()
			if !ok {
				return fmt.Errorf("the comms daemon isn't running")
			}
			addr, err := resolveVI(args[0])
			if err != nil {
				return err
			}
			path := expandUserPath(args[1])
			caption := strings.Join(args[2:], " ")
			if _, err := c.SendFileOn("viber", addr, path, caption); err != nil {
				return err
			}
			fmt.Printf("Sent %s ✅ (%s)\n", path, addr)
			return nil
		},
	}

	var readCount int
	readCommand := &cobra.Command{
		Use:   "read <number|mid|contact> [count]",
		Short: "Show recent Viber history with a contact (from the daemon's store)",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, ok := daemonClient()
			if !ok {
				return fmt.Errorf("the comms daemon isn't running")
			}
			addr, err := resolveVI(args[0])
			if err != nil {
				return err
			}
			count := readCount
			if len(args) > 1 {
				if n, e := strconv.Atoi(args[1]); e == nil && n > 0 {
					count = n
				}
			}
			resp, err := c.ReadOn("viber", addr, count)
			if err != nil {
				return err
			}
			if len(resp.Messages) == 0 {
				fmt.Printf("No stored history with %s yet.\n", addr)
				fmt.Println("(History is kept from when the Viber transport started — older messages aren't stored.)")
				return nil
			}
			for _, m := range resp.Messages { // oldest-first
				who := m.Sender
				if m.Outgoing {
					who = "you"
				}
				body := m.Text
				if m.Kind != "messageText" && m.Kind != "text" {
					if m.File != "" {
						body = "[" + m.Kind + "] " + m.File
					} else if body == "" {
						body = "[" + m.Kind + "]"
					}
				}
				fmt.Printf("[%s] %s: %s\n", time.Unix(m.Date, 0).Format("Jan 02 15:04"), who, body)
			}
			return nil
		},
	}
	readCommand.Flags().IntVar(&readCount, "count", 10, "How many recent messages to show")

	var unreadJSON bool
	unreadCommand := &cobra.Command{
		Use:   "unread",
		Short: "List unread Viber 1:1 messages (from the daemon's store)",
		RunE: func(cmd *cobra.Command, args []string) error {
			c, ok := daemonClient()
			if !ok {
				return fmt.Errorf("the comms daemon isn't running")
			}
			items, err := c.Unread()
			if err != nil {
				return err
			}
			var vi []struct {
				Chat, Sender, Text, File, Ref string
			}
			for _, it := range items {
				if it.Transport != "viber" {
					continue
				}
				vi = append(vi, struct{ Chat, Sender, Text, File, Ref string }{it.Address, it.Sender, it.Text, it.File, it.MsgRef})
			}
			if unreadJSON {
				for _, m := range vi {
					b, _ := json.Marshal(struct {
						ChatID string `json:"chat_id"`
						Sender string `json:"sender"`
						Text   string `json:"text"`
						File   string `json:"file,omitempty"`
						MsgID  string `json:"msg_id"`
					}{m.Chat, m.Sender, m.Text, m.File, m.Ref})
					fmt.Println(string(b))
				}
				return nil
			}
			if len(vi) == 0 {
				fmt.Println("No unread Viber messages.")
				return nil
			}
			for _, m := range vi {
				fmt.Printf("%s [%s]: %s\n", m.Sender, m.Chat, m.Text)
				if m.File != "" {
					fmt.Printf("   [file: %s]\n", m.File)
				}
			}
			return nil
		},
	}
	unreadCommand.Flags().BoolVar(&unreadJSON, "json", false, "Emit messages as JSON lines")

	viCommand.AddCommand(statusCommand, loginCommand, sendCommand, sendFileCommand, readCommand, unreadCommand,
		groupCmd("viber", "Viber"))
	rootCmd.AddCommand(viCommand)
}
