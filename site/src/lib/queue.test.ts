// @vitest-environment node
import { describe, expect, it } from "vitest";
import { type Agent, arrive, emptyQueue, finish, freeHost, waitEvent, waitMessage } from "./queue";

const agent = (id: number): Agent => ({ id, command: `go test ./pkg${id}/...`, pid: 40000 + id });
const hosts = ["m4-mini", "m1-linux", "m1-mini"];

describe("the queue follows rr's host choice", () => {
  it("gives each new run the next unlocked host in config order", () => {
    let state = emptyQueue(hosts);
    state = arrive(state, agent(1));
    state = arrive(state, agent(2));
    expect(state.holders["m4-mini"]?.id).toBe(1);
    expect(state.holders["m1-linux"]?.id).toBe(2);
    expect(freeHost(state)).toBe("m1-mini");
  });

  it("makes a run wait when every host is locked, then hands it a host that frees", () => {
    let state = emptyQueue(hosts);
    for (const id of [1, 2, 3, 4]) state = arrive(state, agent(id));
    expect(state.waiting.map((a) => a.id)).toEqual([4]);
    expect(freeHost(state)).toBeUndefined();
    state = finish(state, "m1-linux");
    expect(state.holders["m1-linux"]?.id).toBe(4);
    expect(state.waiting).toEqual([]);
  });

  it("hands a freed host to the run that has waited longest", () => {
    let state = emptyQueue(hosts);
    for (const id of [1, 2, 3, 4, 5]) state = arrive(state, agent(id));
    state = finish(state, "m1-mini");
    expect(state.holders["m1-mini"]?.id).toBe(4);
    expect(state.waiting.map((a) => a.id)).toEqual([5]);
  });

  it("frees a host when nobody is waiting", () => {
    let state = arrive(emptyQueue(hosts), agent(1));
    state = finish(state, "m4-mini");
    expect(freeHost(state)).toBe("m4-mini");
  });

  it("says what it waits on, as rr does for runs on this machine", () => {
    expect(waitMessage("m4-mini", agent(1))).toBe(
      "All hosts locked by your own runs: m4-mini: 'go test ./pkg1/...' (pid 40001, this machine); waiting up to 5m0s",
    );
    expect(JSON.parse(waitEvent("m4-mini", agent(1)))).toMatchObject({
      phase: "connect",
      status: "waiting",
    });
  });
});
