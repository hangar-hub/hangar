package hfapi

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/hangar-hub/hangar/internal/auth"
	"github.com/hangar-hub/hangar/internal/httpx"
	"github.com/hangar-hub/hangar/internal/xet"
)

// Xet token response headers (Xet research §1.3).
const (
	headerXetCASURL     = "X-Xet-Cas-Url"
	headerXetToken      = "X-Xet-Access-Token" //nolint:gosec // a header name, not a credential.
	headerXetExpiration = "X-Xet-Token-Expiration"
)

// xetWriteToken serves GET /api/{type}s/{repo}/xet-write-token/{rev}
// [?create_pr=1] through xet.Ingestor (03-hf-api.md "Xet"). The literal
// revision `None` means the default branch.
func (h *Handler) xetWriteToken(w http.ResponseWriter, r *http.Request, ref repoRef, rev string) {
	createPR := httpx.QueryBool(r.URL.Query(), "create_pr", false)
	action := auth.ActionWrite
	if createPR {
		action = auth.ActionDiscuss
	}
	rp, ok := h.load(w, r, ref, action)
	if !ok {
		return
	}
	if h.d.Settings.XetReject {
		h.writeBadRequest(w, r, xet.RejectMessage)
		return
	}
	if rev == "None" || rev == "" {
		rev = rp.DefaultBranch
	}
	tok, err := h.d.Xet.IssueWriteToken(r.Context(), xet.TokenRequest{
		Principal: httpx.Principal(r.Context()), Repo: rp.ID, RepoUUID: rp.UUID, Revision: rev, CreatePR: createPR,
	})
	if err != nil {
		switch {
		case errors.Is(err, xet.ErrRejected):
			h.writeBadRequest(w, r, xet.RejectMessage)
		case errors.Is(err, xet.ErrScope):
			h.writeForbidden(w, r, "You cannot upload to "+rp.ID.Path()+".")
		default:
			h.internalError(w, r, err)
		}
		return
	}
	hdr := w.Header()
	hdr.Set("Cache-Control", "no-store")
	hdr.Set(headerXetCASURL, tok.CASURL)
	hdr.Set(headerXetToken, tok.AccessToken)
	hdr.Set(headerXetExpiration, strconv.FormatInt(tok.Exp, 10))
	httpx.WriteJSON(w, r, http.StatusOK, tok)
}

// xetReadToken serves GET /api/{type}s/{repo}/xet-read-token/{rev}
// ("Xet downloads"): a read token for the CAS, for any principal that may
// read the Repo's files. huggingface_hub reads the token from the headers
// and hf_xet from the JSON body, so both carry it.
func (h *Handler) xetReadToken(w http.ResponseWriter, r *http.Request, ref repoRef, rev string) {
	rp, ok := h.load(w, r, ref, auth.ActionReadFiles)
	if !ok {
		return
	}
	if rev == "None" || rev == "" {
		rev = rp.DefaultBranch
	}
	tok, err := h.d.XetReader.IssueReadToken(r.Context(), xet.TokenRequest{
		Principal: httpx.Principal(r.Context()), Repo: rp.ID, RepoUUID: rp.UUID, Revision: rev,
	})
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	hdr := w.Header()
	hdr.Set("Cache-Control", "no-store")
	hdr.Set(headerXetCASURL, tok.CASURL)
	hdr.Set(headerXetToken, tok.AccessToken)
	hdr.Set(headerXetExpiration, strconv.FormatInt(tok.Exp, 10))
	httpx.WriteJSON(w, r, http.StatusOK, tok)
}
