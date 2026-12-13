import { expect, test } from "@playwright/test";
import { API_BASE } from "./fixtures";
import { createTestApi } from "./helpers";

test("pinned comments remain visible alongside the issue Activity", async ({ page }) => {
  const api = await createTestApi();
  try {
    const workspace = (await api.getWorkspaces())[0]!;
    const issue = await api.createIssue("Pinned report and Activity");
    const pinned = await api.createComment(issue.id, "Pinned release decision");
    const unpinned = await api.createComment(issue.id, "Ordinary follow-up");
    const response = await page.request.post(`${API_BASE}/api/comments/${pinned.id}/pin`, {
      headers: {
        Authorization: `Bearer ${api.getToken()}`,
        "X-Workspace-ID": workspace.id,
      },
    });
    expect(response.ok()).toBe(true);
    await page.addInitScript((token) => {
      localStorage.setItem("multica_token", token!);
      localStorage.setItem("multica:chat:isOpen", "false");
    }, api.getToken());

    await page.goto(`/${workspace.slug}/issues/${issue.identifier}`);
    const pinnedRegion = page.getByRole("region", { name: "Pinned comments" });
    await expect(pinnedRegion.getByText("Pinned release decision")).toBeVisible();
    await expect(page.locator(`#comment-${unpinned.id}`)).toContainText("Ordinary follow-up");
    await expect(pinnedRegion.getByText("Ordinary follow-up")).toHaveCount(0);
  } finally {
    await api.cleanup();
  }
});
