import type { EventData, Handoff } from "./types";

// isAsk matches ask_coworker as each harness names it: mcp__tahoma__ask_coworker, tahoma.ask_coworker.
const isAsk = (tool?: string): boolean => /(^|__|\.)ask_coworker$/.test(tool || "");

export interface AskCall<ID = number | string> {
  id: ID;
  text?: string;
}

// pairAsks gives each of a turn's ask_coworker calls that went through the handoff it made: the
// one whose first turn (AskedRun) is the run the call's result names, "Asked Wren (run 12). …"
// (ask_coworker). Asks made together reach the database in any order, so the order of the calls
// says nothing of which handoff is whose. A call left over is paired only when it is the one
// call and the one handoff left over, and not when its result names a run and the handoff has
// another: those are known to be different asks (the call's handoff is gone, and the handoff's
// call isn't among these). Otherwise it stays a tool call, and the handoffs left over get rows
// of their own. calls are {id, text}: a call's id and its result's text (askCalls). It returns
// a Map from a call's id to its handoff.
export function pairAsks<ID = number | string, H extends Pick<Handoff, "AskedRun"> = Handoff>(
  calls: AskCall<ID>[],
  asks: H[]
): Map<ID, H> {
  const by = new Map<ID, H>();
  const left = new Set(asks);
  const rest: Array<{ id: ID; run: number }> = [];
  for (const c of calls) {
    const run = +(/\(run (\d+)\)/.exec(c.text || "")?.[1] || 0);
    const h = run ? asks.find((item) => item.AskedRun === run && left.has(item)) : undefined;
    if (h) {
      by.set(c.id, h);
      left.delete(h);
    } else {
      rest.push({ id: c.id, run });
    }
  }
  const [h] = left;
  if (rest.length === 1 && left.size === 1 && !(rest[0].run && h.AskedRun)) by.set(rest[0].id, h);
  return by;
}

export interface ToolCallRow {
  row: number;
  x: EventData;
}

// askCalls picks the ask_coworker calls that went through from a turn's tool calls, as pairAsks
// takes them. tcs are {row, x}: a call's event's RowID and its data; results are the turn's
// tool results by tool_id, and resultCounts (when given) counts how many tool_result events
// arrived for each tool_id. A call is known by its RowID, which Tahoma gave it. Its tool_id
// is the harness's word: one that two calls share, or that received more than one result, says
// nothing of whose result it is, so neither is taken, and a call can't pass for another by
// using its id.
export function askCalls(
  tcs: ToolCallRow[],
  results: Record<string, EventData | undefined>,
  resultCounts?: Record<string, number>
): AskCall<number>[] {
  const n = new Map<string | undefined, number>();
  tcs.forEach((c) => n.set(c.x.tool_id, (n.get(c.x.tool_id) || 0) + 1));
  return tcs
    .filter(({ x }) => {
      const res = x.tool_id ? results[x.tool_id] : undefined;
      return (
        isAsk(x.tool) &&
        n.get(x.tool_id) === 1 &&
        !!res &&
        !res.is_error &&
        (!resultCounts || resultCounts[x.tool_id!] === 1)
      );
    })
    .map((c) => ({ id: c.row, text: results[c.x.tool_id!]?.text }));
}
