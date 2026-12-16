import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from "@tanstack/react-router";
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { Me } from "@/api/types";
import { meKey } from "@/lib/session";
import { NamespacePage } from "./NamespacePage";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

const ada: Me = {
  id: "00000000-0000-0000-0000-00000000000a",
  username: "ada",
  display_name: "Ada Lovelace",
  is_admin: true,
  has_password: false,
  orgs: [],
};

const oidcMember = {
  username: "caio",
  display_name: "Caio Salgado",
  role: "read",
  source: "oidc",
};

type Put = { path: string; body: unknown };

function renderOrg(me: Me, members: unknown[]): Put[] {
  const puts: Put[] = [];
  vi.stubGlobal("fetch", async (input: Request | string, init?: RequestInit) => {
    const req =
      typeof input === "string" ? new Request(new URL(input, "http://hangar.test"), init) : input;
    const path = new URL(req.url).pathname;
    if (req.method === "PUT") {
      puts.push({ path, body: await req.json() });
      return Response.json({}, { status: 200 });
    }
    if (path.endsWith("/namespaces/acme")) {
      return Response.json({
        name: "acme",
        kind: "org",
        display_name: "Acme",
        member_count: members.length,
      });
    }
    if (path.endsWith("/orgs/acme/members")) {
      return Response.json({ items: members });
    }
    if (path.endsWith("/repos") || path.endsWith("/collections")) {
      return Response.json({ items: [] });
    }
    return new Response(null, { status: 204 });
  });
  const qc = new QueryClient();
  qc.setQueryData(meKey, me);
  const root = createRootRoute();
  const org = createRoute({
    getParentRoute: () => root,
    path: "/acme",
    component: () => <NamespacePage ns="acme" />,
  });
  const router = createRouter({
    routeTree: root.addChildren([org]),
    history: createMemoryHistory({ initialEntries: ["/acme?tab=members"] }),
  });
  render(
    <QueryClientProvider client={qc}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
  return puts;
}

describe("NamespacePage Members tab", () => {
  it("lets an Instance admin change the Role of an OIDC-sourced member", async () => {
    const puts = renderOrg(ada, [oidcMember]);
    const combo = await screen.findByRole("combobox", { name: "Role of caio" });
    expect(combo).toHaveValue("read");
    expect(screen.getByText("From OIDC groups")).toBeInTheDocument();
    await userEvent.selectOptions(combo, "write");
    await waitFor(() =>
      expect(puts).toEqual([
        { path: "/api/hangar/v1/orgs/acme/members/caio", body: { role: "write" } },
      ]),
    );
  });

  it("shows callers who cannot administer the Organisation the role as a badge", async () => {
    renderOrg({ ...ada, is_admin: false }, [oidcMember]);
    expect(await screen.findByText("read")).toBeInTheDocument();
    expect(screen.queryByRole("combobox", { name: "Role of caio" })).not.toBeInTheDocument();
  });
});
