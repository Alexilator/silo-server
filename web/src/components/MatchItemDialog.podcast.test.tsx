import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, within } from "@testing-library/react";
import { expect, it, vi } from "vitest";

import { installV2Recorder, v2Recorder } from "@/test/v2Recorder";
import MatchItemDialog from "./MatchItemDialog";

vi.mock("@/api/v2/request", async () => (await import("@/test/v2Recorder")).mockV2Request());
installV2Recorder();

it("searches only the podcast term and applies the selected publisher's collection to the local show", async () => {
  const hints = "GET /api/v2/admin/items/{id}/match/hints";
  const search = "POST /api/v2/admin/items/{id}/match/search";
  const apply = "POST /api/v2/admin/items/{id}/match/apply";
  const candidates = ["31", "12"].map((id) => ({
    title: "Field Notes",
    publisher: `Publisher ${id}`,
    image_url: `https://example.org/${id}.jpg`,
    provider_ids: { "itunes-podcast": id },
    sources: ["iTunes"],
  }));
  v2Recorder.answer(hints, { title: "Scanned title", year: 0, provider_ids: {} });
  v2Recorder.answer(search, { candidates, truncated: false });
  v2Recorder.answer(apply, { content_id: "local-show", updated: true });
  const onOpenChange = vi.fn();
  render(
    <QueryClientProvider client={new QueryClient()}>
      <MatchItemDialog
        item={{
          content_id: "local-show",
          type: "podcast",
          title: "Old match",
          year: 2020,
          library_id: 7,
          versions: [],
        }}
        open
        onOpenChange={onOpenChange}
      />
    </QueryClientProvider>,
  );
  const term = screen.getByRole("textbox", { name: "Search Term" });
  await vi.waitFor(() => expect(term).toHaveValue("Scanned title"));
  expect(screen.getAllByRole("textbox")).toEqual([term]);
  expect(screen.queryByRole("spinbutton")).not.toBeInTheDocument();
  fireEvent.change(term, { target: { value: " Field Notes " } });
  fireEvent.click(screen.getByRole("button", { name: "Search" }));

  const hits = await screen.findAllByTestId("match-candidate");
  const second = screen.getByRole("button", { name: /Publisher 12/ });
  expect(hits).toEqual([screen.getByRole("button", { name: /Publisher 31/ }), second]);
  expect(within(second).getByAltText("")).toHaveAttribute("src", "https://example.org/12.jpg");
  expect(v2Recorder.callsOf(search).map((call) => call.body)).toEqual([
    { title: "Field Notes", library_id: "7", limit: 500 },
  ]);
  fireEvent.click(second);
  fireEvent.click(screen.getByRole("button", { name: "Apply Match" }));
  await vi.waitFor(() => expect(onOpenChange).toHaveBeenCalledWith(false));
  expect(v2Recorder.callsOf(apply)).toMatchObject([
    {
      path: "/api/v2/admin/items/local-show/match/apply",
      body: { library_id: "7", provider_ids: { "itunes-podcast": "12" } },
    },
  ]);
});
