import { render, screen, fireEvent } from "@testing-library/svelte";
import { describe, expect, it, vi } from "vitest";
import FailedResult from "./FailedResult.svelte";

describe("FailedResult", () => {
  it("names the domain whose test failed", () => {
    render(FailedResult, { props: { domain: "example.com" } });
    expect(screen.getByRole("heading").textContent).toBe("Test could not be completed");
    expect(screen.getByTestId("failed-view").textContent).toContain(
      "The test of example.com stopped with an error and produced no result.",
    );
  });

  it("calls onnewtest when the button is clicked", async () => {
    const handler = vi.fn();
    render(FailedResult, { props: { domain: "example.com", onnewtest: handler } });
    await fireEvent.click(screen.getByTestId("new-test-button"));
    expect(handler).toHaveBeenCalledOnce();
  });
});
