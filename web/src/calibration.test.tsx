import { render, screen } from "@testing-library/react";
import { describe, it, expect } from "vitest";
import { AttemptUsage } from "./calibration";
describe("attempt usage", () => {
  it("preserves missing counts and legacy turns", () => {
    const { container, rerender } = render(<AttemptUsage lang="en" />);
    expect(container.textContent).toBe("");
    rerender(
      <AttemptUsage
        lang="en"
        attempts={[
          {
            index: 1,
            stage: "generation",
            context_usage: {
              estimated_input_tokens: 990001,
              adjusted_input_tokens: 990001,
              output_reserve: 32,
              source: "base",
              factor_bps: 10000,
              feedback_only: true,
            },
          },
        ]}
      />,
    );
    expect(screen.getByText("Actual input —")).toBeTruthy();
    expect(screen.getByText(/feedback only/)).toBeTruthy();
  });
});
