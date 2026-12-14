"""Deletion helpers for isolated acceptance fixtures, never used by the console."""

import asyncio
import json


def check_preview(preview, server):
    assert preview["server_id"] == server["id"] and preview["name"] == server["name"]
    reasons = {b["reason"] for b in preview["blockers"]}
    if reasons:
        assert "delete_token" not in preview
    else:
        assert preview["delete_token"]
    return reasons


async def submit_deletion(api, server, *, teardown=False, secret=None):
    """Only repeat a known rejection, never an accepted or ambiguous request."""
    path = "servers/" + server["id"]
    for _ in range(120):
        response = await api.fetch(path + "/delete-preview", method="POST")
        if teardown and response.status == 404:
            return None
        assert response.status == 200, response.status
        preview = (await response.json())["data"]
        if secret:
            assert secret not in json.dumps(preview)
        reasons = check_preview(preview, server)
        if reasons:
            assert reasons == {"server_busy"} or teardown and reasons <= {"active_tasks", "deletion_running"}, reasons
        else:
            response = await api.fetch(path, method="DELETE", data=dict(
                confirm_server_name=server["name"], delete_token=preview["delete_token"],
                confirm_original_server_destroyed=False))
            body = await response.json()
            if response.status == 202:
                return body["data"]["operation_id"]
            error = body.get("error", {})
            reason = error.get("details", {}).get("reason")
            assert (response.status, error.get("code"), reason) == (409, "CONFLICT", "server_busy"), (
                path, response.status, error.get("code"), reason)
        await asyncio.sleep(.25)
    raise TimeoutError("Fixture server remained busy during deletion: " + path)


async def open_deletion(page, server):
    """A task completion can trigger a refresh just before the dialog opens."""
    suffix = "/servers/" + server["id"] + "/delete-preview"
    for _ in range(60):
        async with page.expect_response(lambda r: r.url.endswith(suffix) and r.request.method == "POST") as response:
            await page.get_by_role("button", name="彻底删除", exact=True).click()
        reply = await response.value
        assert reply.status == 200
        reasons = check_preview((await reply.json())["data"], server)
        if not reasons:
            return
        assert reasons == {"server_busy"}, reasons
        dialog = page.get_by_role("dialog")
        await dialog.get_by_role("button", name="取消", exact=True).click()
        await asyncio.sleep(.25)
    raise TimeoutError("Fixture server remained busy during preview")
