import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { makeApi, type Api } from "../../src/api";
import { BackupsPage } from "../../src/backups";
import { nativeBackupDownload, parseContentDispositionFilename } from "../../src/backup-records";

const ticket = "a".repeat(64);
const review = (name: string, format: string) => ({
  confirm_token:"confirm", expires_at:"2027-01-01T00:00:00Z",
  blockers:[],warnings:[],scope:{download_filename:name,download_format:format,download_size_bytes:217*1024**3},
});
afterEach(() => {
  document.querySelectorAll('iframe[name^="backup-download-"]').forEach(frame=>frame.remove());
  vi.restoreAllMocks();
});

it("validates the RFC5987 attachment filename",()=>{
  expect(parseContentDispositionFilename("attachment; filename*=utf-8''%E4%B8%AD%E6%96%87.sql")).toBe("中文.sql");
  expect(parseContentDispositionFilename('attachment; filename="../escape.sql"')).toBeNull();
  expect(parseContentDispositionFilename('inline; filename="x.tar.gz"')).toBeNull();
});

it("keeps existing authenticated direct API attachment response", async()=>{
  vi.spyOn(globalThis,"fetch").mockResolvedValueOnce(new Response(new Uint8Array([1,2,3]),{
    headers:{"Content-Type":"application/gzip","Content-Disposition":"attachment; filename=x.tar.gz"},
  }));
  const {data}=await makeApi("master")<Response>("/workload-backups/record/download",{method:"POST",headers:{Accept:"application/gzip"}});
  expect(data).toBeInstanceOf(Response);
});

it.each([
  ["/workload-backups/record/download", {object_id:"original",confirm_token:"confirm"}, "records.tar.gz", "tar_gz"],
  ["/workload-backups/record/download", {object_id:"archive",mode:"archive_member",confirm_token:"confirm"}, "中文.tar.gz", "tar_gz"],
  ["/backup-objects/group/download",{confirm_token:"confirm"},"group.tar","tar"],
  ["/workload-backups/record/download",{confirm_token:"confirm"},"db.sql","raw"],
] as const)("hands off %s through a native POST (including 217GiB)", async(path,body,filename,format)=>{
  const api=vi.fn(async(_path: string, _options?: RequestInit)=>({data:{ticket}}));
  const notify=vi.fn();
  const submit=vi.spyOn(HTMLFormElement.prototype,"submit").mockImplementation(function(this:HTMLFormElement){
    expect(this.method).toBe("post");
    expect(new URL(this.action).pathname).toBe("/api/v1/backup-native-download");
    expect(new URL(this.action).search).toBe("");
    expect([...new FormData(this).entries()]).toEqual([["ticket",ticket]]);
    expect(document.querySelector('iframe[name="'+this.target+'"]')).not.toBeNull();
  });
  await nativeBackupDownload(api as unknown as Api,path,body,review(filename,format),notify);
  expect(api).toHaveBeenCalledTimes(1);
  expect(api.mock.calls[0][0]).toBe(path+"-ticket");
  expect(JSON.parse(String((api.mock.calls[0][1] as RequestInit).body))).toEqual(body);
  expect(submit).toHaveBeenCalledTimes(1);
  expect(notify).toHaveBeenCalledWith(expect.objectContaining({tone:"blue"}));
});

it("does not submit an invalid or rejected ticket",async()=>{
  const submit=vi.spyOn(HTMLFormElement.prototype,"submit").mockImplementation(()=>{});
  const invalid=vi.fn(async()=>({data:{ticket:"https://wrong.example/"}}));
  await expect(nativeBackupDownload(invalid as unknown as Api,"/workload-backups/a/download",{},review("a.tar","tar"),vi.fn())).rejects.toThrow();
  const failure=vi.fn(async()=>{throw new Error("preview stale");});
  await expect(nativeBackupDownload(failure as unknown as Api,"/workload-backups/a/download",{},review("a.tar","tar"),vi.fn())).rejects.toThrow("preview stale");
  expect(submit).not.toHaveBeenCalled();
});

it("the real backup record UI confirms then submits a native ticket, not progress",async()=>{
  const api:Api=(async(path:string, options?:RequestInit)=>{
    if(path==="/backup-system/status")return {data:{mode:"v2_active",schema_generation:9}};
    if(path==="/workload-backups/bk-100")return {data:{
      id:"bk-100",source_kind:"workload",workload_name:"生产库",template_id:"tpl-1",version:1,revision:1,
      manifest_digest:"abc",status:"available",size_bytes:217*1024**3,entry_count:3,protected:false,source_verified:true,
      saved_at:"2026-12-24T00:00:00Z",objects:[{id:"obj-1",kind:"original",store_id:"store-1",status:"available",size_bytes:217*1024**3,digest:"digest",backup_ids:["bk-100"]}],
    }};
    if(path.startsWith("/workload-backups/bk-100/events"))return {data:[],meta:{total:0}};
    if(path==="/workload-backups/bk-100/download-preview")return {data:review("bk-100.tar.gz","tar_gz")};
    if(path==="/workload-backups/bk-100/download-ticket"){
      expect(JSON.parse(String(options?.body))).toEqual({object_id:"obj-1",confirm_token:"confirm"});
      return {data:{ticket}};
    }
    throw new Error("unexpected API path "+path);
  }) as Api;
  const submit=vi.spyOn(HTMLFormElement.prototype,"submit").mockImplementation(()=>{});
  render(<BackupsPage api={api} refresh={0} selectedId="records:bk-100"/>);
  fireEvent.click(await screen.findByRole("button",{name:"下载业务文件"}));
  await screen.findByText("bk-100.tar.gz");
  fireEvent.click(await screen.findByRole("button",{name:"确认下载"}));
  await waitFor(()=>expect(submit).toHaveBeenCalledTimes(1));
  expect(screen.queryByRole("progressbar")).toBeNull();
});
