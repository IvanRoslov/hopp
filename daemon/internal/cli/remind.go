package cli

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/IvanRoslov/hopp/internal/remind"
	"github.com/spf13/cobra"
)

// reminderView mirrors internal/api.reminderResponse.
type reminderView struct {
	ID        int64  `json:"id"`
	To        string `json:"to"`
	From      string `json:"from"`
	Body      string `json:"body"`
	Every     string `json:"every"`
	Source    string `json:"source"`
	Status    string `json:"status"`
	DueAt     int64  `json:"due_at"`
	Attempts  int    `json:"attempts"`
	CreatedAt int64  `json:"created_at"`
}

// setter names who set the reminder. The brackets keep the two that are no
// session apart from session ids.
func (r reminderView) setter() string {
	switch {
	case r.Source == "watch":
		return "(daemon)"
	case r.From == "":
		return "(terminal)"
	}
	return r.From
}

// localTime renders a reminder's time as --at takes it.
func localTime(ts int64) string {
	return time.Unix(ts, 0).Format("2006-01-02 15:04")
}

// newRemindCmd is `hopp remind [text]`: have the daemon hand a text back later.
func newRemindCmd() *cobra.Command {
	var file, to, in, at, every string
	cmd := &cobra.Command{
		Use:   "remind [<text> | -] (--in <delay> | --at <time> | --every <schedule>)",
		Short: "Set a reminder for yourself or another session",
		Long: "Stores a reminder and prints its id and the time it is first due. When that time comes the\n" +
			"daemon sends the text to the recipient: the calling session, or the session or mailbox named by\n" +
			"--to, which is required outside a session. The text comes from the argument, from -f/--file, or\n" +
			"from stdin. Give exactly one of --in, --at and --every. Times are the Mac's local time.",
		Example: "  # once, after a delay in minutes, hours or days\n" +
			"  hopp remind \"check the build\" --in 48h\n" +
			"  # once, at a set time\n" +
			"  hopp remind \"send the report\" --at \"2026-12-28 10:00\"\n" +
			"  # again and again: \"day HH:MM\" or weekdays, \"mon HH:MM\" or \"mon,thu HH:MM\"\n" +
			"  hopp remind \"plan the week\" --every \"mon 10:00\"",
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 1 {
				return &usageError{message: "the reminder text is one argument: put it in quotes"}
			}
			req := map[string]any{}
			given := 0
			for _, name := range []string{"in", "at", "every"} {
				if cmd.Flags().Changed(name) {
					given++
				}
			}
			if given != 1 {
				return &usageError{message: "give exactly one of --in, --at or --every"}
			}
			switch {
			case cmd.Flags().Changed("in"):
				d, err := remind.ParseIn(in)
				if err != nil {
					return &usageError{message: err.Error()}
				}
				req["due_at"] = time.Now().Add(d).Unix()
			case cmd.Flags().Changed("at"):
				t, err := remind.ParseAt(at, time.Local)
				if err != nil {
					return &usageError{message: err.Error()}
				}
				// The daemon's own allowance for a time that is just behind.
				if time.Since(t) > time.Minute {
					return &usageError{message: "the time " + at + " is in the past"}
				}
				req["due_at"] = t.Unix()
			default:
				// Checked here to refuse as --in and --at do; the daemon
				// computes the times from the text.
				if _, err := remind.ParseEvery(every); err != nil {
					return &usageError{message: "--every: " + err.Error()}
				}
				req["every"] = every
			}
			// A blank --to, from an unset variable perhaps, must not turn
			// into a reminder to the caller.
			if cmd.Flags().Changed("to") && strings.TrimSpace(to) == "" {
				return &usageError{message: "--to wants a session or a mailbox name"}
			}
			from := os.Getenv("HOPP_SESSION_ID")
			if from != "" {
				req["from"] = from
			}
			if to == "" {
				to = from
			}
			if to == "" {
				return &usageError{message: "outside a hopp session, name the recipient with --to <session or mailbox>"}
			}
			req["to"] = to
			body, err := noteText(cmd, args, file, "reminder")
			if err != nil {
				return err
			}
			req["body"] = body

			c, _, err := connect(true)
			if err != nil {
				return err
			}
			var r reminderView
			if err := c.Post("/v1/reminders", req, &r); err != nil {
				return err
			}
			if flags.JSON {
				return printJSON(cmd, r)
			}
			cmd.Printf("#%d  %s\n", r.ID, localTime(r.DueAt))
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&in, "in", "", "once, after this delay: 30m, 48h or 3d")
	f.StringVar(&at, "at", "", "once, at this local time: \"2026-12-28 10:00\"")
	f.StringVar(&every, "every", "", "repeat: \"day 09:00\" or \"mon,thu 10:00\"")
	f.StringVar(&to, "to", "", "the session or mailbox to remind (default: this session)")
	f.StringVarP(&file, "file", "f", "", "read the text from this file")
	return cmd
}

// newRemindersCmd is `hopp reminders`: list the open reminders, and
// `hopp reminders cancel <id>...`.
func newRemindersCmd() *cobra.Command {
	var all bool
	cmd := &cobra.Command{
		Use:   "reminders",
		Short: "List open reminders (your own inside a session, unless --all)",
		Long: "Lists the reminders that have not finished, soonest first, with who set each and how\n" +
			"often sending it has failed. Inside a session they are that session's own; --all lists\n" +
			"everyone's, as does running it outside a session.\n" +
			"`hopp reminders cancel <id>...` cancels reminders.",
		Example: "  hopp reminders\n  hopp reminders --all\n  hopp reminders cancel 3 4",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			path := "/v1/reminders"
			if own := os.Getenv("HOPP_SESSION_ID"); own != "" && !all {
				path += "?" + url.Values{"to": {own}}.Encode()
			}
			c, _, err := connect(true)
			if err != nil {
				return err
			}
			var raw json.RawMessage
			if err := c.Get(path, nil, &raw); err != nil {
				return err
			}
			if flags.JSON {
				return printRaw(cmd, raw)
			}
			var resp struct {
				Reminders []reminderView `json:"reminders"`
			}
			if err := json.Unmarshal(raw, &resp); err != nil {
				return err
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tDUE\tREPEAT\tFROM\tTO\tSTATUS\tSOURCE\tTEXT")
			for _, r := range resp.Reminders {
				status := r.Status
				if r.Attempts > 0 {
					status += fmt.Sprintf(", %d failed", r.Attempts)
				}
				fmt.Fprintf(tw, "#%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.ID, localTime(r.DueAt), dash(r.Every), r.setter(), r.To,
					status, r.Source, cutLine(r.Body, 80))
			}
			return tw.Flush()
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "everyone's reminders, not only this session's")
	cmd.AddCommand(newRemindersCancelCmd())
	return cmd
}

func newRemindersCancelCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "cancel <id>...",
		Short:   "Cancel reminders",
		Example: "  hopp reminders cancel 3 4",
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return &usageError{message: "usage: hopp reminders cancel <id>..."}
			}
			ids := make([]string, 0, len(args))
			for _, a := range args {
				id := strings.TrimPrefix(a, "#")
				if _, err := strconv.ParseInt(id, 10, 64); err != nil {
					return &usageError{message: "a reminder id is a number, got " + strconv.Quote(a)}
				}
				ids = append(ids, id)
			}
			c, _, err := connect(true)
			if err != nil {
				return err
			}
			for _, id := range ids {
				var r reminderView
				if err := c.Post(apiPath("v1", "reminders", id, "cancel"), nil, &r); err != nil {
					return err
				}
				cmd.Println(r.ID)
			}
			return nil
		},
	}
}
