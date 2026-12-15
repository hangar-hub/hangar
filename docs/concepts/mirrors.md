---
title: Self-hosted Hugging Face mirror with git history
description: "Run your own Hugging Face mirror: Hangar mirrors Repos from huggingface.co with their Commit SHAs, and can work as a pull-through caching proxy."
---

# Mirrors and Upstreams

Hangar is a self-hosted Hugging Face mirror. It copies the Repos you choose from huggingface.co, or from another hub, into your own storage, keeps their Repo IDs and Commit SHAs, and serves them to your tools through `HF_ENDPOINT`. Unlike a public mirror such as hf-mirror.com, it runs on your own servers, and it can also hold models that exist nowhere else.

## Upstreams

An Upstream is a hub that speaks the Hugging Face Hub API. huggingface.co is built in, with the ID `huggingface`. Admins can add others, such as another Hangar Instance or a corporate mirror, under **Admin**, **Upstreams**, and turn any of them off.

Requests to an Upstream use your own upstream token if you saved one (**Settings**, **Upstream tokens**), otherwise the Instance token configured for that Upstream, otherwise none.

An Upstream can be on your local network, such as another Hangar Instance on the LAN. Hangar connects to an Upstream's own host wherever it is, but follows a redirect to a private address only when the Upstream's own host is private too, so huggingface.co or another public Upstream cannot point Hangar at services inside your network. Hangar never connects to link-local or cloud metadata addresses. If Hangar reaches Upstreams through a proxy (`HTTPS_PROXY`), the proxy decides which addresses it can reach.

## Mirrors keep upstream IDs

A Pull of `jinaai/jina-embeddings-v3` creates the Repo `jinaai/jina-embeddings-v3` in Hangar, with the same Commit SHAs. That is what makes `HF_ENDPOINT` a drop-in swap.

- The first Pull into an unknown Namespace creates it as an Organisation owned by the Instance. Admins can hand it to a user or Organisation later.
- If a local Namespace already has the name, the Pull fails unless the admin sets a prefix for that Upstream (`upstreams.<id>.namespace_prefix`, such as `hf-`). Prefixed Mirrors such as `hf-jinaai/jina-embeddings-v3` no longer work as drop-in replacements.
- Mirrors are read-only to `git push` and the commit API, so they stay identical to the Upstream. A Namespace admin can **detach** a Mirror, which turns it into an ordinary Repo that keeps its history.

## Partial mirrors

A Partial mirror has the full git history but only some LFS objects, for example one GGUF quantisation. Files that are not held show as **Not in arsenal** in the UI and the CLI, and you can pull them later.

To remove files from a Mirror, narrow its selection: clear a quant under **Settings**, **Quants to keep**, and save. The files that the new selection no longer takes leave the Arsenal at once and show as **Not in arsenal**. Explicit paths of a cleared quant, such as files that Pull-through fetched, go with it. A Mirror with no quant left holds no files; it keeps the history. Garbage collection deletes an object after `gc.grace_period` once no Repo holds it, so an object that another Repo also holds stays.

## Tracking

A Mirror can follow its upstream branch (`--track` on `hangar pull`, or **Track upstream** in the UI). It then checks for new Commits on a schedule, six-hourly by default, and pulls new versions of the files it already selected. A GGUF quant selection follows the quant, not a file name, so a renamed file of the same quant is still followed. Commits replaced by an upstream force-push stay reachable under `refs/hangar/previous/<time>`, so nothing pinned to them breaks.

## Pull-through

Pull-through is off by default. When it is on (`pull.pull_through.enabled`) and a Repo ID matches `pull.pull_through.allow`, a Hub API or git request for a Repo that is not in the Arsenal starts a Pull automatically, and a download of a file that is not present starts that file's Pull and streams it as it arrives. With Pull-through on, Hangar works as a caching proxy for huggingface.co: clients ask Hangar for any allowed Repo, and Hangar fetches and keeps it on first use.

## Related pages

- [Pulls and Dependencies](pulls.md): what a Pull fetches, and the code a Repo depends on.
- [Pull your first model](../get-started/first-pull.md): pull a whole Repo or one quant.
- [Air-gapped Instances](../guides/air-gapped.md): use another Hangar Instance as the Upstream.
- [Importing an existing cache](../guides/import.md): add models you already have without downloading them again.
