package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"ash/internal/casework"
	"ash/internal/guard"
	"ash/internal/skills"
)

// ---------------------------------------------------------------------------
// ashx skills
// ---------------------------------------------------------------------------

func cmdSkills(o *options, args []string) error {
	cfg, err := loadConfig(o)
	if err != nil {
		return err
	}
	dirs := cfg.Skills.SkillDirs()
	set, err := skills.Load(dirs, cfg.Skills.Disabled)
	if err != nil {
		return err
	}
	sub := "list"
	if len(args) > 0 {
		sub, args = args[0], args[1:]
	}
	need := func(what string) (string, error) {
		if len(args) == 0 {
			return "", fmt.Errorf("ashx skills %s needs %s", sub, what)
		}
		return args[0], nil
	}
	find := func() (*skills.Skill, error) {
		name, err := need("a skill name")
		if err != nil {
			return nil, err
		}
		sk, ok := set.Get(name)
		if !ok {
			return nil, fmt.Errorf("no skill %q in %s", name, strings.Join(dirs, ", "))
		}
		return sk, nil
	}
	switch sub {
	case "list", "ls":
		if o.format == "json" {
			return json.NewEncoder(os.Stdout).Encode(set.Skills)
		}
		if len(set.Skills) == 0 {
			fmt.Printf("no skills in %s\n", strings.Join(dirs, ", "))
			fmt.Println("install some with: ashx skills install owner/repo[/path][@ref]")
			return nil
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "SKILL\tON\tSOURCE\tDESCRIPTION")
		for _, sk := range set.Skills {
			on := "yes"
			if !sk.Enabled {
				on = "no"
			}
			src := "local"
			if sk.Source != nil {
				src = sk.Source.Repo
			}
			desc := sk.Description
			if sk.Error != "" {
				desc = "error: " + sk.Error
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", sk.Name, on, src, truncateTo(desc, 90))
		}
		return tw.Flush()
	case "show":
		sk, err := find()
		if err != nil {
			return err
		}
		body, err := sk.Body()
		if err != nil {
			return err
		}
		fmt.Printf("%s -- %s\n%s\n\n%s", sk.Name, sk.Description, sk.Dir, body)
		if len(sk.Files) > 0 {
			fmt.Printf("\nfiles:\n  %s\n", strings.Join(sk.Files, "\n  "))
		}
		return nil
	case "install", "add", "update":
		spec, err := need("owner/repo[/path][@ref] or a github.com URL")
		if err != nil {
			return err
		}
		g, err := skills.ParseGitHub(spec)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(dirs[0], 0o755); err != nil {
			return err
		}
		ctx, cancel := signalContext()
		defer cancel()
		fmt.Fprintf(os.Stderr, "fetching %s...\n", g)
		got, err := skills.Install(ctx, dirs[0], g, skills.InstallOptions{Replace: o.replace || sub == "update", Token: githubToken()})
		if err != nil {
			return err
		}
		for _, sk := range got {
			fmt.Printf("installed %s in %s\n", sk.Name, sk.Dir)
		}
		fmt.Println("review what an installed skill says before relying on it: agents read it as instructions")
		return nil
	case "remove", "rm":
		sk, err := find()
		if err != nil {
			return err
		}
		if err := skills.Remove(sk); err != nil {
			return err
		}
		fmt.Printf("removed %s\n", sk.Dir)
		return nil
	case "enable", "disable":
		sk, err := find()
		if err != nil {
			return err
		}
		var keep []string
		for _, d := range cfg.Skills.Disabled {
			if d != sk.Name {
				keep = append(keep, d)
			}
		}
		if sub == "disable" {
			keep = append(keep, sk.Name)
		}
		cfg.Skills.Disabled = keep
		if err := cfg.Save(); err != nil {
			return err
		}
		fmt.Printf("%sd %s (%s)\n", sub, sk.Name, cfg.Path)
		return nil
	case "new", "create":
		name, err := need("a name")
		if err != nil {
			return err
		}
		sk, err := skills.Create(dirs[0], name, o.summary, o.notes)
		if err != nil {
			return err
		}
		fmt.Printf("created %s\nedit %s/%s to write it\n", sk.Name, sk.Dir, skills.Filename)
		return nil
	}
	return fmt.Errorf("unknown skills command %q (list, show, install, update, remove, enable, disable, new)", sub)
}

// ---------------------------------------------------------------------------
// ashx investigate: a case worked by agents, in the terminal
// ---------------------------------------------------------------------------

func cmdInvestigate(o *options, args []string) error {
	var inputs []string
	for len(args) > 0 {
		if _, err := os.Stat(args[0]); err != nil {
			break
		}
		inputs, args = append(inputs, args[0]), args[1:]
	}
	if len(inputs) == 0 {
		return errors.New("ashx investigate needs the ticket's attachments: pt-stalk directories or archives, pmm-dumps, error logs")
	}
	question := strings.TrimSpace(strings.Join(args, " "))
	if o.question != "" {
		question = o.question
	}
	s := &server{base: *o, cache: map[string]*analysed{}}
	if err := s.openCases(); err != nil {
		return err
	}
	defer s.cases.Store.Close()

	// Approvals are asked on the terminal; without one every ask is denied.
	interactive := false
	if fi, err := os.Stdin.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
		interactive = true
	}
	in := bufio.NewReader(os.Stdin)
	s.gate.Notify = func(r *guard.Request, decided, allowed bool, note string) {
		if decided {
			return
		}
		if !interactive {
			go s.gate.Decide(r.ID, false, false, "no terminal to ask on")
			return
		}
		go func() {
			fmt.Fprintf(os.Stderr, "\n%s wants to call %s %s\nallow? [y]es / [a]lways for this case / [N]o: ",
				r.Role, r.Tool, truncateTo(r.Input, 300))
			ans, _ := in.ReadString('\n')
			switch strings.ToLower(strings.TrimSpace(ans)) {
			case "y", "yes":
				s.gate.Decide(r.ID, true, false, "")
			case "a", "always":
				s.gate.Decide(r.ID, true, true, "")
			default:
				s.gate.Decide(r.ID, false, false, "the engineer said no")
			}
		}()
	}

	c := &casework.Case{Ticket: strings.ToUpper(o.ticket), Dir: strings.Join(inputs, "\n"), Question: question, Anyway: o.anyway}
	if o.ticketFile != "" {
		b, err := os.ReadFile(o.ticketFile)
		if err != nil {
			return err
		}
		c.TicketText = string(b)
	}
	if err := s.cases.Store.CreateCase(c); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "case %d in %s\n", c.ID, s.cases.Store.Path)

	evs, unsub := s.bus.Subscribe(c.ID)
	defer unsub()
	ctx, cancel := signalContext()
	defer cancel()
	if err := s.cases.Investigate(c.ID, o.anyway); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			s.cases.Stop(c.ID)
			time.Sleep(300 * time.Millisecond)
			return ctx.Err()
		case ev := <-evs:
			switch ev.Type {
			case "activity":
				a := ev.Data.(*casework.Activity)
				if o.verbose || (a.Kind != "result" && a.Kind != "thinking") {
					fmt.Fprintf(os.Stderr, "%-10s %-9s %s\n", a.Role, a.Kind, truncateTo(oneLine(a.Text), 200))
				}
			case "case":
				cs := ev.Data.(*casework.Case)
				switch cs.Status {
				case casework.StatusDrafted:
					fmt.Println(cs.Draft)
					if cs.DraftMeta != nil && len(cs.DraftMeta.Unresolved) > 0 {
						fmt.Fprintf(os.Stderr, "\nwarning: the draft still names %s without a basis\n", strings.Join(cs.DraftMeta.Unresolved, ", "))
					}
					fmt.Fprintf(os.Stderr, "\ncase %d drafted; open it in `ashx serve` to review, chat or revise\n", cs.ID)
					s.cases.Stop(c.ID)
					return nil
				case casework.StatusDeclined:
					fmt.Fprintf(os.Stderr, "declined: %s\n(-anyway investigates regardless)\n", strings.Join(cs.Reasons, "; "))
					s.cases.Stop(c.ID)
					return nil
				case casework.StatusFailed:
					s.cases.Stop(c.ID)
					return errors.New(cs.Error)
				}
			}
		}
	}
}
