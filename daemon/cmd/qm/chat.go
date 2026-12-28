package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
)

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type streamEvent struct {
	V     int    `json:"v"`
	Event string `json:"event"`
}

func writeEvent(w io.Writer, event string, fields map[string]any) error {
	out := map[string]any{"v": jsonVersion, "event": event}
	for k, v := range fields {
		out[k] = v
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "%s\n", raw)
	return err
}

// readPrompt joins arguments or reads stdin, never keeping the text on disk.
func readPrompt(inv *invocation, args []string) (string, error) {
	if len(args) > 0 {
		return strings.Join(args, " "), nil
	}
	if stdinTerminal() {
		return "", failf(exitUsage, "give the text as an argument or pipe it on stdin")
	}
	raw, err := io.ReadAll(io.LimitReader(inv.stdin, 1<<20))
	if err != nil {
		return "", failf(exitUsage, "could not read stdin")
	}
	text := strings.TrimRight(string(raw), "\r\n")
	if strings.TrimSpace(text) == "" {
		return "", failf(exitUsage, "no text on stdin")
	}
	return text, nil
}

// parseTemperature reports whether --temperature was set explicitly.
func parseTemperature(fs *flag.FlagSet, temp *float64) (bool, error) {
	set := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "temperature" {
			set = true
		}
	})
	if set && (*temp < 0 || *temp > 2) {
		return false, failf(exitUsage, "temperature must be between 0 and 2")
	}
	return set, nil
}

func runChat(inv *invocation) (*result, error) {
	fs := flag.NewFlagSet("chat", flag.ContinueOnError)
	local := fs.Bool("local", false, "")
	shared := fs.Bool("shared", false, "")
	system := fs.String("system", "", "")
	maxTokens := fs.Uint64("max-tokens", 0, "")
	temperature := fs.Float64("temperature", 0, "")
	noStream := fs.Bool("no-stream", false, "")
	args, err := parseFlags(fs, inv.args)
	if err != nil {
		return nil, err
	}
	if *local && *shared {
		return nil, failf(exitUsage, "choose either --local or --shared, not both")
	}
	if len(args) == 0 {
		return nil, failf(exitUsage, "chat needs a model id")
	}
	tempSet, err := parseTemperature(fs, temperature)
	if err != nil {
		return nil, err
	}
	if *maxTokens > 1<<20 {
		return nil, failf(exitUsage, "max-tokens is too large")
	}
	prompt, err := readPrompt(inv, args[1:])
	if err != nil {
		return nil, err
	}
	messages := make([]chatMessage, 0, 2)
	if strings.TrimSpace(*system) != "" {
		messages = append(messages, chatMessage{Role: "system", Content: *system})
	}
	messages = append(messages, chatMessage{Role: "user", Content: prompt})
	var temp *float64
	if tempSet {
		v := *temperature
		temp = &v
	}
	if *shared {
		return runSharedChat(inv, args[0], messages, *maxTokens, temp, !*noStream)
	}
	return runLocalChat(inv, args[0], messages, *maxTokens, temp, !*noStream)
}

func scanSSE(r io.Reader, fn func(payload string) (bool, error)) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 8<<20)
	var data []string
	flush := func() (bool, error) {
		if len(data) == 0 {
			return false, nil
		}
		payload := strings.Join(data, "\n")
		data = data[:0]
		return fn(payload)
	}
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			if stop, err := flush(); err != nil || stop {
				return err
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			v := strings.TrimPrefix(line, "data:")
			v = strings.TrimPrefix(v, " ")
			data = append(data, v)
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	_, err := flush()
	return err
}

func mapSharedError(err error) error {
	var ae *apiError
	if errors.As(err, &ae) {
		msg := strings.ToLower(ae.msg)
		switch {
		case strings.Contains(msg, "no eligible shared route"),
			strings.Contains(msg, "not enough donors"),
			strings.Contains(msg, "shared mode is full"),
			strings.Contains(msg, "shared capacity unavailable"):
			return failf(exitNoRoute, "%s", ae.msg)
		}
	}
	return err
}

func runLocalChat(inv *invocation, modelID string, messages []chatMessage, maxTokens uint64, temp *float64, stream bool) (*result, error) {
	body := map[string]any{"messages": messages}
	if maxTokens > 0 {
		body["maxTokens"] = maxTokens
	}
	if temp != nil {
		body["temperature"] = *temp
	}
	resp, err := inv.c.do(inv.ctx, true, http.MethodPost, "/api/models/"+url.PathEscape(modelID)+"/chat", body, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var reply, thinking strings.Builder
	var labels, answeredBy json.RawMessage
	var shortened bool
	var eventErr error
	emit := func(event string, fields map[string]any) error {
		if !stream || !inv.asJSON {
			return nil
		}
		return writeEvent(inv.stdout, event, fields)
	}
	err = scanSSE(resp.Body, func(payload string) (bool, error) {
		if payload == "[DONE]" {
			return true, nil
		}
		var ev struct {
			Delta      string          `json:"delta"`
			Thinking   bool            `json:"thinking"`
			Shortened  bool            `json:"shortened"`
			Error      string          `json:"error"`
			Labels     json.RawMessage `json:"labels"`
			AnsweredBy json.RawMessage `json:"answeredBy"`
		}
		if json.Unmarshal([]byte(payload), &ev) != nil {
			return false, nil
		}
		if ev.Error != "" {
			eventErr = failf(exitFailed, "%s", ev.Error)
			return true, nil
		}
		switch {
		case len(ev.Labels) > 0:
			labels = ev.Labels
			if err := emit("labels", map[string]any{"labels": ev.Labels}); err != nil {
				return true, err
			}
		case len(ev.AnsweredBy) > 0:
			answeredBy = ev.AnsweredBy
			if err := emit("answeredBy", map[string]any{"answeredBy": ev.AnsweredBy}); err != nil {
				return true, err
			}
		case ev.Shortened:
			shortened = true
			if err := emit("shortened", nil); err != nil {
				return true, err
			}
		case ev.Thinking:
			if err := emit("thinking", nil); err != nil {
				return true, err
			}
		case ev.Delta != "":
			reply.WriteString(ev.Delta)
			if stream {
				if inv.asJSON {
					if err := emit("delta", map[string]any{"text": ev.Delta}); err != nil {
						return true, err
					}
				} else if _, err := io.WriteString(inv.stdout, ev.Delta); err != nil {
					return true, err
				}
			}
		}
		return false, nil
	})
	if eventErr != nil {
		return nil, eventErr
	}
	if err != nil {
		if inv.ctx.Err() != nil {
			return nil, failf(exitFailed, "stopped")
		}
		return nil, failf(exitUnavailable, "Quiltmesh's answer was interrupted")
	}
	data := map[string]any{"reply": reply.String()}
	if thinking.Len() > 0 {
		data["thinking"] = thinking.String()
	}
	if len(answeredBy) > 0 {
		data["answeredBy"] = answeredBy
	}
	if len(labels) > 0 {
		data["labels"] = labels
	}
	if shortened {
		data["shortened"] = true
	}
	if !stream {
		return &result{data: data, text: func(w io.Writer) {
			fmt.Fprintln(w, reply.String())
		}}, nil
	}
	if inv.asJSON {
		if err := writeEvent(inv.stdout, "done", data); err != nil {
			return nil, failf(exitFailed, "could not write output")
		}
	} else if reply.Len() > 0 {
		fmt.Fprintln(inv.stdout)
	}
	return streamedResult, nil
}

type sharedChatResponse struct {
	Reply          string          `json:"reply"`
	Thinking       string          `json:"thinking,omitempty"`
	Manifest       string          `json:"manifest,omitempty"`
	RequestID      string          `json:"requestId,omitempty"`
	SessionID      string          `json:"sessionId,omitempty"`
	LeaseID        string          `json:"leaseId,omitempty"`
	DonorID        string          `json:"donorId,omitempty"`
	ReceiptID      string          `json:"receiptId,omitempty"`
	Receipt        json.RawMessage `json:"receipt,omitempty"`
	Labels         json.RawMessage `json:"labels,omitempty"`
	Stages         json.RawMessage `json:"stages,omitempty"`
	ProjectServers bool            `json:"projectServers,omitempty"`
}

func sharedData(out sharedChatResponse, reply, thinking string) map[string]any {
	if reply == "" {
		reply = out.Reply
	}
	if thinking == "" {
		thinking = out.Thinking
	}
	data := map[string]any{"reply": reply}
	if thinking != "" {
		data["thinking"] = thinking
	}
	for key, val := range map[string]string{
		"manifest": out.Manifest, "requestId": out.RequestID, "sessionId": out.SessionID,
		"leaseId": out.LeaseID, "donorId": out.DonorID, "receiptId": out.ReceiptID,
	} {
		if val != "" {
			data[key] = val
		}
	}
	if len(out.Receipt) > 0 {
		data["receipt"] = out.Receipt
	}
	if len(out.Labels) > 0 {
		data["labels"] = out.Labels
	}
	if len(out.Stages) > 0 {
		data["stages"] = out.Stages
	}
	if out.ProjectServers {
		data["projectServers"] = true
	}
	return data
}

func runSharedChat(inv *invocation, modelID string, messages []chatMessage, maxTokens uint64, temp *float64, stream bool) (*result, error) {
	body := map[string]any{"messages": messages, "stream": stream}
	if maxTokens > 0 {
		body["maxTokens"] = maxTokens
	}
	if temp != nil {
		body["sampling"] = map[string]any{"temperatureMilli": uint64(math.Round(*temp * 1000))}
	}
	resp, err := inv.c.do(inv.ctx, true, http.MethodPost, "/api/models/"+url.PathEscape(modelID)+"/shared-chat", body, nil)
	if err != nil {
		return nil, mapSharedError(err)
	}
	if !strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		var out sharedChatResponse
		err := inv.c.decodeResponse(resp, &out)
		if err != nil {
			return nil, err
		}
		if !stream {
			data := sharedData(out, out.Reply, out.Thinking)
			return &result{data: data, text: func(w io.Writer) {
				fmt.Fprintln(w, out.Reply)
			}}, nil
		}
		if inv.asJSON {
			if out.Reply != "" {
				if err := writeEvent(inv.stdout, "delta", map[string]any{"text": out.Reply}); err != nil {
					return nil, failf(exitFailed, "could not write output")
				}
			}
			if out.Labels != nil {
				_ = writeEvent(inv.stdout, "labels", map[string]any{"labels": out.Labels})
			}
			data := sharedData(out, out.Reply, out.Thinking)
			if err := writeEvent(inv.stdout, "done", data); err != nil {
				return nil, failf(exitFailed, "could not write output")
			}
		} else {
			fmt.Fprintln(inv.stdout, out.Reply)
		}
		return streamedResult, nil
	}
	defer resp.Body.Close()
	var reply, thinking strings.Builder
	var labels json.RawMessage
	var out sharedChatResponse
	var eventErr error
	waitingPos := 0
	emit := func(event string, fields map[string]any) error {
		if !inv.asJSON {
			return nil
		}
		return writeEvent(inv.stdout, event, fields)
	}
	err = scanSSE(resp.Body, func(payload string) (bool, error) {
		if payload == "[DONE]" {
			return true, nil
		}
		var ev struct {
			Labels  json.RawMessage `json:"labels"`
			Waiting *struct {
				Position int `json:"position"`
			} `json:"waiting"`
			Connecting     bool    `json:"connecting"`
			Thinking       string  `json:"thinking"`
			Delta          *string `json:"delta"`
			Done           bool    `json:"done"`
			ProjectServers bool    `json:"projectServers"`
			Error          string  `json:"error"`
			Code           string  `json:"code"`
			Needed         int     `json:"needed"`
		}
		if json.Unmarshal([]byte(payload), &ev) != nil {
			return false, nil
		}
		if len(ev.Labels) > 0 {
			labels = ev.Labels
			if err := emit("labels", map[string]any{"labels": ev.Labels}); err != nil {
				return true, err
			}
		}
		if ev.Waiting != nil {
			if ev.Waiting.Position > 0 && ev.Waiting.Position != waitingPos {
				waitingPos = ev.Waiting.Position
				if inv.asJSON {
					if err := emit("waiting", map[string]any{"position": waitingPos}); err != nil {
						return true, err
					}
				} else {
					fmt.Fprintf(inv.stderr, "waiting for donors (position %d)\n", waitingPos)
				}
			}
		}
		if ev.Connecting {
			if inv.asJSON {
				if err := emit("connecting", nil); err != nil {
					return true, err
				}
			} else {
				fmt.Fprintln(inv.stderr, "connecting to donors")
			}
		}
		if ev.Thinking != "" {
			thinking.WriteString(ev.Thinking)
			if err := emit("thinking", map[string]any{"text": ev.Thinking}); err != nil {
				return true, err
			}
		}
		if ev.Delta != nil && *ev.Delta != "" {
			reply.WriteString(*ev.Delta)
			if inv.asJSON {
				if err := emit("delta", map[string]any{"text": *ev.Delta}); err != nil {
					return true, err
				}
			} else if _, err := io.WriteString(inv.stdout, *ev.Delta); err != nil {
				return true, err
			}
		}
		if ev.Done {
			out.ProjectServers = ev.ProjectServers
			return true, nil
		}
		if ev.Error != "" {
			if ev.Code == "no_route" || ev.Code == "full" {
				eventErr = failf(exitNoRoute, "%s", ev.Error)
			} else {
				eventErr = failf(exitFailed, "%s", ev.Error)
			}
			return true, nil
		}
		return false, nil
	})
	if eventErr != nil {
		return nil, eventErr
	}
	if err != nil {
		if inv.ctx.Err() != nil {
			return nil, failf(exitFailed, "stopped")
		}
		return nil, failf(exitUnavailable, "Quiltmesh's answer was interrupted")
	}
	out.Labels = labels
	data := sharedData(out, reply.String(), thinking.String())
	if inv.asJSON {
		if err := emit("done", data); err != nil {
			return nil, failf(exitFailed, "could not write output")
		}
	} else if reply.Len() > 0 {
		fmt.Fprintln(inv.stdout)
	}
	return streamedResult, nil
}

type embedResponse struct {
	Model    string          `json:"model"`
	Dim      int             `json:"dim"`
	Pooling  string          `json:"pooling,omitempty"`
	Vectors  [][]float32     `json:"vectors"`
	Truncate bool            `json:"truncate,omitempty"`
	Labels   json.RawMessage `json:"labels,omitempty"`
}

func runEmbed(inv *invocation) (*result, error) {
	fs := flag.NewFlagSet("embed", flag.ContinueOnError)
	local := fs.Bool("local", false, "")
	shared := fs.Bool("shared", false, "")
	truncate := fs.Bool("truncate", false, "")
	args, err := parseFlags(fs, inv.args)
	if err != nil {
		return nil, err
	}
	if *local && *shared {
		return nil, failf(exitUsage, "choose either --local or --shared, not both")
	}
	if len(args) == 0 {
		return nil, failf(exitUsage, "embed needs a model id")
	}
	text, err := readPrompt(inv, args[1:])
	if err != nil {
		return nil, err
	}
	var resp *http.Response
	if *shared {
		resp, err = inv.c.do(inv.ctx, true, http.MethodPost, "/api/models/"+url.PathEscape(args[0])+"/shared-embeddings", map[string]any{"input": []string{text}}, nil)
		if err != nil {
			return nil, mapSharedError(err)
		}
	} else {
		body := map[string]any{"input": []string{text}, "truncate": *truncate}
		resp, err = inv.c.do(inv.ctx, true, http.MethodPost, "/api/models/"+url.PathEscape(args[0])+"/embeddings", body, nil)
		if err != nil {
			return nil, err
		}
	}
	var out embedResponse
	if err := inv.c.decodeResponse(resp, &out); err != nil {
		return nil, err
	}
	return &result{out, func(w io.Writer) {
		if len(out.Vectors) == 0 {
			fmt.Fprintln(w, "[]")
			return
		}
		raw, err := json.Marshal(out.Vectors[0])
		if err == nil {
			fmt.Fprintln(w, string(raw))
		}
	}}, nil
}
