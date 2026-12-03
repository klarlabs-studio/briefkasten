package mcpserver

import (
	"context"
	"encoding/json"
	"strings"

	mcp "go.klarlabs.de/mcp"
	"go.klarlabs.de/mcp/server"

	"go.klarlabs.de/briefkasten/application"
	"go.klarlabs.de/briefkasten/domain"
	"go.klarlabs.de/briefkasten/infrastructure/mailheaders"
)

// registerResources exposes mailbox and outbox state as MCP resources —
// all reads route through the application service.
func registerResources(srv *mcp.Server, svc *application.Service, ob *application.Outbox) {
	srv.Resource("email://capabilities").
		Name("Mailbox capabilities").
		Description("Effective mailbox operation limits, supported search filters, and safe curation semantics.").
		MimeType("application/json").
		Handler(func(ctx context.Context, uri string, args map[string]string) (*server.ResourceContent, error) {
			payload := map[string]any{"bulk_limit": svc.BulkLimit(), "search_filters": []string{"from"}}
			if caps, err := svc.CurationCapabilities(ctx, args["account"], args["folder"]); err == nil {
				payload["curation"] = caps
			}
			return jsonResource(uri, payload)
		})

	srv.Resource("email://outbound").
		Name("Outbound mail setup").
		Description("Whether outbound email tools are enabled and how to configure authenticated TLS delivery.").
		MimeType("application/json").
		Handler(func(_ context.Context, uri string, _ map[string]string) (*server.ResourceContent, error) {
			payload := map[string]any{
				"enabled": ob != nil,
				"tools":   []string{"email.send", "email.reply", "email.forward", "email.send_status", "email.retry"},
			}
			if ob == nil {
				payload["setup"] = "Add the following to the config file used by your MCP server (--config, BRIEFKASTEN_CONFIG, or briefkasten.yaml in its working directory). Use a sender address verified by your SMTP provider:\n\noutbox:\n  dir: ./outbox\n  from: you@example.com\n  smtp:\n    addr: smtp.example.com:587\n    username: you@example.com\n\nSet BRIEFKASTEN_SMTP_PASSWORD in the server's environment or configure SMTP OAuth2. STARTTLS is the default. Use implicit_tls: true if your provider requires implicit TLS (commonly port 465). Restart the server, read email://outbound again to verify enabled and from, then use an approved test send and email.send_status to verify delivery. See the Sending section in the README."
			} else {
				payload["status"] = "Outbound tools are enabled. Sending requires explicit human confirmation; delivery is asynchronous and can be tracked with email.send_status."
				if from := ob.From(); from != "" {
					payload["from"] = from
				}
			}
			return jsonResource(uri, payload)
		})

	srv.Resource("email://inbox").
		Name("Inbox").
		Description("Unread message ids in the mailbox.").
		MimeType("application/json").
		Handler(func(ctx context.Context, uri string, _ map[string]string) (*server.ResourceContent, error) {
			ids, err := svc.ListUnread(ctx, "", "")
			if err != nil {
				return nil, err
			}
			return jsonResource(uri, map[string]any{"unread": ids})
		})

	srv.Resource("email://inbox/{id}").
		Name("Inbox message").
		Description("Raw RFC 5322 message by id — read or unread; reading never marks a message seen.").
		MimeType("message/rfc822").
		Handler(func(ctx context.Context, uri string, params map[string]string) (*server.ResourceContent, error) {
			raw, err := svc.Read(ctx, "", "", params["id"])
			if err != nil {
				return nil, err
			}
			return &server.ResourceContent{URI: uri, MimeType: "message/rfc822", Text: string(raw)}, nil
		})

	srv.Resource("email://inbox/{id}/headers").
		Name("Inbox message headers").
		Description("Parsed headers (from, to, subject, date, message_id) by id, read or unread — triage without fetching the full message.").
		MimeType("application/json").
		Handler(func(ctx context.Context, uri string, params map[string]string) (*server.ResourceContent, error) {
			h, err := svc.ReadHeaders(ctx, "", "", params["id"])
			if err != nil {
				return nil, err
			}
			return jsonResource(uri, h)
		})

	srv.ResourceCompletion("email://inbox/{id}").
		Handler(func(ctx context.Context, _ server.CompletionRef, arg server.CompletionArgument) (*server.CompletionResult, error) {
			return completeMessageIDs(ctx, svc, arg.Value)
		})

	srv.Resource("email://folders").
		Name("Folders").
		Description("Available mailbox folders, plus where email.archive and email.delete would file (and how each destination was decided).").
		MimeType("application/json").
		Handler(func(ctx context.Context, uri string, _ map[string]string) (*server.ResourceContent, error) {
			folders, err := svc.Folders(ctx, "")
			if err != nil {
				return nil, err
			}
			payload := map[string]any{"folders": folders}
			// Curation destinations ride along so the answer to "where
			// would this go?" is available before asking a human to
			// approve a move. Best-effort: a backend that cannot report
			// them must not break folder listing.
			if plan, err := svc.CurationPlan(ctx, "", ""); err == nil {
				payload["curation"] = plan
			}
			return jsonResource(uri, payload)
		})

	srv.Resource("email://accounts").
		Name("Accounts").
		Description("Configured mailbox accounts; \"default\" is the primary.").
		MimeType("application/json").
		Handler(func(_ context.Context, uri string, _ map[string]string) (*server.ResourceContent, error) {
			return jsonResource(uri, map[string]any{"accounts": svc.Accounts()})
		})

	srv.Resource("email://outbox").
		Name("Outbox").
		Description("Outbound message ids grouped by lifecycle state (queued, sending, sent, failed).").
		MimeType("application/json").
		Handler(func(_ context.Context, uri string, _ map[string]string) (*server.ResourceContent, error) {
			if ob == nil {
				return jsonResource(uri, map[string][]string{})
			}
			summary, err := ob.Summary()
			if err != nil {
				return nil, err
			}
			return jsonResource(uri, summary)
		})

	srv.Resource("email://outbox/{id}").
		Name("Outbox message").
		Description("Outbound message status by outbox id.").
		MimeType("application/json").
		Handler(func(_ context.Context, uri string, params map[string]string) (*server.ResourceContent, error) {
			if ob == nil {
				return nil, errNoOutbox
			}
			msg, err := ob.Status(params["id"])
			if err != nil {
				return nil, err
			}
			return jsonResource(uri, msg)
		})
}

// completeMessageIDs suggests message ids beginning with prefix, drawn
// from the whole mailbox: the surfaces that complete an id — the inbox
// resource, the draft_reply prompt — serve read and unread mail alike.
//
// A backend that cannot scope falls back to the unread set. That is safe
// here in a way it never is for email.list: these are typing hints, not
// an answer about what is unread, so the fallback offers fewer
// suggestions rather than passing read mail off as unread.
func completeMessageIDs(ctx context.Context, svc *application.Service, prefix string) (*server.CompletionResult, error) {
	ids, err := svc.List(ctx, "", "", domain.ScopeAll)
	if err != nil {
		if ids, err = svc.ListUnread(ctx, "", ""); err != nil {
			return nil, err
		}
	}
	var out []string
	for _, id := range ids {
		if strings.HasPrefix(id, prefix) {
			out = append(out, id)
		}
	}
	return &server.CompletionResult{Values: out, Total: len(out)}, nil
}

// parseHeaders extracts the triage-relevant headers from a raw RFC 5322
// message. Best-effort: an unparsable message yields empty fields rather
// than an error — the raw resource stays available either way.
func parseHeaders(raw []byte) map[string]any {
	h := mailheaders.Parse(raw)
	return map[string]any{"from": h.From, "to": h.To, "subject": h.Subject, "date": h.Date, "message_id": h.MessageID}
}

func jsonResource(uri string, payload any) (*server.ResourceContent, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return &server.ResourceContent{URI: uri, MimeType: "application/json", Text: string(raw)}, nil
}
