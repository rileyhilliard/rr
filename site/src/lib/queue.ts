// The Queue board's model of rr's host choice (findAvailableHost and
// roundRobinWait in internal/cli/loadbalance.go): a run takes the first unlocked
// host in `hosts:` order; when every host is locked it joins each host's queue and
// retries every POLL_MS. A freed host goes to the run that has waited longest.
// content-drift.test.ts checks the messages and the retry interval against the Go.
export type Agent = { id: number; command: string; pid: number };
export type QueueState = {
  hosts: string[];
  /** Host name → the agent holding its lock. */
  holders: Record<string, Agent | undefined>;
  /** Agents waiting for any host, longest wait first. */
  waiting: Agent[];
};

export const WAIT_TIMEOUT = "5m0s";

export function emptyQueue(hosts: string[]): QueueState {
  return { hosts, holders: {}, waiting: [] };
}

/** The first unlocked host in config order, or undefined when all are locked. */
export function freeHost(state: QueueState): string | undefined {
  return state.hosts.find((host) => !state.holders[host]);
}

/** A new run: lock the first free host, or join the back of the queue. */
export function arrive(state: QueueState, agent: Agent): QueueState {
  const host = freeHost(state);
  if (host) return { ...state, holders: { ...state.holders, [host]: agent } };
  return { ...state, waiting: [...state.waiting, agent] };
}

/** A run finishes: its lock is released and the longest waiter, if any, takes the host. */
export function finish(state: QueueState, host: string): QueueState {
  const [next, ...waiting] = state.waiting;
  return { ...state, holders: { ...state.holders, [host]: next }, waiting };
}

/** waitMessage for runs on this machine: the holder rr names is one of yours. */
export function waitMessage(host: string, holder: Agent): string {
  return `All hosts locked by your own runs: ${host}: '${holder.command}' (pid ${holder.pid}, this machine); waiting up to ${WAIT_TIMEOUT}`;
}

/** The JSON event a waiting run writes to stderr (roundRobinWait), trimmed of `holders`. */
export function waitEvent(host: string, holder: Agent): string {
  return JSON.stringify({
    type: "phase",
    phase: "connect",
    status: "waiting",
    details: { message: waitMessage(host, holder), wait_timeout_s: 300 },
  });
}
