import { fireEvent, screen, waitFor } from "@testing-library/react";
import { render } from "./render-notifications";
import { expect, it } from "vitest";
import { BackupsPage } from "../../src/backups";
import { Plans } from "../../src/backup-plans";
import { PlanEditor, scheduleLabel } from "../../src/backup-plan-editor";
import { BackupPhaseProgress } from "../../src/backup-batches";
import { mockApi } from "./component-api";

const preview = { confirm_token:"scope-ticket", scope:{}, warnings:[], blockers:[] };

it("备份计划列表快捷启用仍要确认范围，停用不会执行备份", async ()=>{
 let enabled=false;
 let revision=1;
 const writes:string[]=[];
 const api=mockApi((path,options)=>{
   if(path==="/backup-plans")return [{
     id:"p",name:"每日备份",enabled,revision,
     schedule:{cron:"0 5 * * *",timezone:"Asia/Shanghai",catch_up:true},
     groups:[{mode:"serial",members:[{member_id:"m",workload_id:"wl",requires_success:[],on_failure:"continue",source:{workload_name:"nginx",server_name:"本地服务器",server_id:"s"}}]}],
     retention:{mode:"calendar"},retry:{max_retries:0,interval_sec:60},next_runs:["2027-01-02T05:00:00+08:00"]
   }];
   if(path==="/backup-plans/p/preview"){writes.push(path);return preview;}
   if(path==="/backup-plans/p/enable"||path==="/backup-plans/p/disable"){
     const data=JSON.parse(String(options.body));
     expect(data.revision).toBe(revision);
     if(path.endsWith("/enable"))expect(data.confirm_token).toBe("scope-ticket");
     enabled=path.endsWith("/enable");revision++;writes.push(path);return {};
   }
   if(path==="/backup-storage")return {destinations:[]};
   return [];
 });
 render(<Plans api={api} refresh={0}/>);
 expect((await screen.findByRole("switch")).getAttribute("aria-checked")).toBe("false");
 expect(screen.queryByRole("button",{name:"手动执行"})).toBeNull();
 expect(screen.queryByRole("button",{name:"编辑"})).toBeNull();
 fireEvent.click(screen.getByRole("switch"));
 const confirm=await screen.findByRole<HTMLButtonElement>("button",{name:"确认启用"});
 await waitFor(()=>expect(confirm.disabled).toBe(false));
 fireEvent.click(confirm);
 await waitFor(()=>expect(screen.getByRole("switch").getAttribute("aria-checked")).toBe("true"));
 fireEvent.click(screen.getByRole("switch"));
 await waitFor(()=>expect(screen.getByRole("switch").getAttribute("aria-checked")).toBe("false"));
 expect(writes).toEqual(["/backup-plans/p/preview","/backup-plans/p/enable","/backup-plans/p/disable"]);
});
it("计划时间友好显示保留原 Cron 语义",()=>{
 expect(scheduleLabel("0 5 * * *")).toBe("每天 05:00");
 expect(scheduleLabel("30 7 * * 0")).toBe("每周日 07:30");
 expect(scheduleLabel("0 23 15 * *")).toBe("每月 15 日 23:00");
 expect(scheduleLabel("*/10 * * * *")).toBe("自定义 · */10 * * * *");
});
it("计划批量选择成员与周日调度保留准确 Cron",async()=>{
 let body: any;
 const api=mockApi((path,options)=>{
   if(path==="/workloads")return ["a","b"].map(id=>({id,name:id==="a"?"nginx":"mysql",server_id:"s",deployed_version:1}));
   if(path==="/servers")return [{id:"s",name:"本地服务器"}];
   if(path==="/backup-storage")return {destinations:[]};
   if(path.endsWith("/backup-options"))return {supported:true};
   if(path==="/backup-plans"&&options.method==="POST"){body=JSON.parse(String(options.body));return {id:"p"};}
   return [];
 });
 render(<PlanEditor api={api} close={()=>{}} saved={()=>{}}/>);
 fireEvent.change(await screen.findByLabelText("计划名称"),{target:{value:"备份"}});
 fireEvent.change(screen.getByLabelText("执行周期"),{target:{value:"weekly"}});
 fireEvent.change(screen.getByLabelText("星期"),{target:{value:"0"}});
 fireEvent.change(screen.getByLabelText("执行时间"),{target:{value:"05:30"}});
 fireEvent.click(await screen.findByRole("button",{name:"批量添加"}));
 fireEvent.click(await screen.findByRole("checkbox",{name:"nginx · 本地服务器"}));
 fireEvent.click(await screen.findByRole("checkbox",{name:"mysql · 本地服务器"}));
 fireEvent.click(screen.getByRole("button",{name:"添加已选 2 个"}));
 fireEvent.click(screen.getByRole("button",{name:"保存计划"}));
 await waitFor(()=>expect(body?.schedule.cron).toBe("30 5 * * 0"));
 expect(body.groups[0].members.map((m:{workload_id:string})=>m.workload_id)).toEqual(["a","b"]);
});
it("双盘校验阶段真实字节与未知总量不混用、历史不继续动画",()=>{
 const common={generation:"g",started_at:"2027-01-01T00:00:00Z",observed_at:"2027-01-01T00:00:10Z"};
 const {rerender}=render(<BackupPhaseProgress live progress={{...common,phase:"v4_verify_independent_hash",bytes_done:50,bytes_total:100}}/>);
 expect(screen.getByText("独立盘：校验归档 SHA-256")).toBeTruthy();
 expect(screen.getByText("50%")).toBeTruthy();
 rerender(<BackupPhaseProgress live progress={{...common,phase:"v4_verify_independent_structure",bytes_done:50}}/>);
 expect(screen.queryByText("50%")).toBeNull();
 expect(screen.getByRole("progressbar").hasAttribute("value")).toBe(false);
 rerender(<BackupPhaseProgress live={false} progress={{...common,phase:"v4_verify_independent_structure",bytes_done:50}}/>);
 expect(screen.queryByRole("progressbar")).toBeNull();
});

it("storage cards display filesystem format, not filesystem identity",async()=>{
 const primary={id:"p",path:"/data/backup",kind:"primary",status:"ready",min_free_bytes:1,free_bytes:100};
 const independent={...primary,id:"i",path:"/data-backup/backup",kind:"independent"};
 const api=mockApi(path=>path==="/backup-storage"?{
   storage_mode:"dual",primary,independent,destinations:[],limits:{max_item_bytes:100,max_entries:100,fetch_concurrency:1},
   path_inspection:{storage_mode:"dual",same_physical_disk:"no",warnings:[],
     primary:{path:primary.path,exists:true,mount_point:"/data",device:"/dev/sdc1",filesystem:"8:33",filesystem_type:"xfs",free_bytes:100,total_bytes:200,physical_disk:"sdc"},
     independent:{path:independent.path,exists:true,mount_point:"/data-backup",device:"/dev/sda1",filesystem:"8:1",filesystem_type:"ext4",free_bytes:100,total_bytes:200,physical_disk:"sda"}}
 }:[]);
 render(<BackupsPage api={api} refresh={0} selectedId="storage"/>);
 expect(await screen.findByText(/50%.*xfs/)).toBeTruthy();
 expect(await screen.findByText(/50%.*ext4/)).toBeTruthy();
 expect(screen.queryByText(/50%.*8:33/)).toBeNull();
});
