// @vitest-environment jsdom
import { afterEach, describe, expect, it } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import { ServerBadge } from "./ServerBadge";
import { ServerMark } from "./marks";
import { SERVER_LABEL, jellyfinSlotIsEmby, jellyfinSlotKind, setJellyfinSlotKind, watchLabel } from "./servers";

// Silo in the Jellyfin slot is named and drawn as Silo wherever the slot shows.
describe("the Jellyfin slot holding Silo", () => {
  afterEach(() => { cleanup(); setJellyfinSlotKind(undefined); });

  it("relabels and recolours the slot, and goes back", () => {
    setJellyfinSlotKind("silo");
    expect(jellyfinSlotKind()).toBe("silo");
    expect(jellyfinSlotIsEmby()).toBe(false);
    expect(SERVER_LABEL.jellyfin).toBe("Silo");
    expect(watchLabel({ server: "jellyfin", label: "Silo", url: "https://s" })).toBe("Silo");
    render(<ServerBadge server="jellyfin" />);
    const badge = screen.getByText("Silo");
    expect(badge.style.background).toContain("var(--silo)");
    expect(badge.style.color).toBe("var(--silo-ink)");

    setJellyfinSlotKind("anything else");
    expect(jellyfinSlotKind()).toBe("jellyfin");
    expect(SERVER_LABEL.jellyfin).toBe("Jellyfin");
  });

  it("draws Silo's mark", () => {
    setJellyfinSlotKind("silo");
    const { container } = render(<ServerMark server="jellyfin" />);
    expect(container.querySelectorAll("rect")).toHaveLength(3);
    cleanup();
    setJellyfinSlotKind("jellyfin");
    const again = render(<ServerMark server="jellyfin" />);
    expect(again.container.querySelectorAll("rect")).toHaveLength(0);
  });
});
