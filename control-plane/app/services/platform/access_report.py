"""The permission-leak report: what agents can reach that their owners cannot.

Every "may they?" is answered by the policy service. An agent that acts for a person is
always limited to what both may do, so this is about agents that use their own sign-in.
"""
from __future__ import annotations

from datetime import datetime, timedelta, timezone
from typing import Any, Dict, List, Optional, Tuple
from uuid import UUID

from sqlalchemy import func
from sqlalchemy.orm import Session

from app.models.auth import User
from app.models.platform import Agent, Policy, QueryDecision
from app.services.platform import access_findings, access_tables, access_tags, policyd
from app.services.platform.access_findings import Found, shorten
from app.services.platform.access_tables import TableFacts, mine

UNUSED_DAYS = 30
MOST_QUESTIONS = 200_000
KINDS = ("owner_inactive", "no_allow_list", "reaches_more_than_owner", "unused_grant")
FULL_MASKS = ("NULL", "REDACT")

Question = Dict[str, Any]
Answer = Dict[str, Any]


def run(db: Session, bank_id: Optional[UUID]) -> Dict[str, Any]:
    """Refresh every access finding. Joins the caller's transaction. Raises ``Unavailable``."""
    agents = mine(db.query(Agent), Agent, bank_id).filter(Agent.status == "active").order_by(Agent.name).all()
    policies = mine(db.query(Policy), Policy, bank_id).filter(Policy.module == "access", Policy.mode != "off").all()
    active = {row[0] for row in mine(db.query(User.user_id), User, bank_id).filter(User.is_active.is_(True))}
    tables = access_tables.load(db, bank_id)

    found = [_owner_inactive(a) for a in agents if a.owner_user_id not in active]
    owned = [a for a in agents if a.owner_user_id in active]
    engines = _engines(policies)
    found += _no_allow_list(bank_id, agents, engines)
    leaks, checked = _leaks(bank_id, owned, policies, tables, engines)
    found += leaks
    found += _unused_grants(db, bank_id, policies)
    complete = checked == len(owned)
    counts = access_findings.sync(db, bank_id, "access", KINDS, found, close=complete)
    personal = access_tags.refresh_findings(db, bank_id)
    return {"agents": len(agents), "agents_compared": checked, "tables": len(tables), "complete": complete,
            "opened": counts["opened"] + personal["opened"], "closed": counts["closed"] + personal["closed"]}


def _owner_inactive(agent: Agent) -> Found:
    return Found(kind="owner_inactive", severity="high", subject=f"agent:{agent.external_subject}",
                 title=f"{agent.name} still works, but the person responsible for it is no longer active",
                 detail={"agent_id": str(agent.agent_id), "owner": str(agent.owner_user_id)})


def _ask_as(who: str, table: Optional[str] = None, columns: Optional[List[str]] = None,
            tool: Optional[str] = None, engine: str = "") -> Question:
    return {"who": who, "action": "tool" if tool else "query", "tool": tool or "",
            "engine": f"mcp:{tool.split('/')[0]}" if tool else engine,
            "tables": [{"ref": table, "columns": columns}] if table else []}


def _engines(policies: List[Policy]) -> List[str]:
    """Every engine the rules tell apart, and one they do not name. "trino*" is asked as "trino"."""
    named = {e.rstrip("*") for p in policies for e in (p.scope or {}).get("engines") or []}
    return [*sorted(named - {"", "other"}), "other"]


def _no_allow_list(bank_id: Optional[UUID], agents: List[Agent], engines: List[str]) -> List[Found]:
    """Asks about a table and a tool that do not exist: only an agent without a list may use them."""
    questions = []
    for a in agents:
        who = f"agent:{a.external_subject}"
        questions += [_ask_as(who, table="no_such_schema.no_such_table", columns=[], engine=e) for e in engines]
        questions.append(_ask_as(who, tool="no_such_server/no_such_tool"))
    answers = policyd.ask(bank_id, questions, "access")
    found = []
    size = len(engines) + 1
    for i, a in enumerate(agents):
        *of_tables, of_tool = [answer["decision"] != "deny" for answer in answers[size * i:size * (i + 1)]]
        what = ["table"] * any(of_tables) + ["tool"] * of_tool
        if what:
            found.append(Found(
                kind="no_allow_list", severity="medium", subject=f"agent:{a.external_subject}",
                title=f"{a.name} may use every {' and every '.join(what)} that no rule blocks",
                detail={"agent_id": str(a.agent_id), "open": what}))
    return found


def _leaks(bank_id: Optional[UUID], agents: List[Agent], policies: List[Policy],
           tables: Dict[str, TableFacts], engines: List[str]) -> Tuple[List[Found], int]:
    """Compare agents with their owners. Returns the findings and how many agents were compared."""
    tools = sorted({t for p in policies for t in (p.scope or {}).get("tools") or [] if not t.endswith("*")})
    limited: Dict[UUID, Tuple[List[Tuple[str, str]], List[str]]] = {}
    found: List[Found] = []
    asked = 0
    for done, agent in enumerate(agents):
        owner = f"user:{agent.owner_user_id}"
        if agent.owner_user_id not in limited:
            limited[agent.owner_user_id] = _limits_of(bank_id, owner, tables, tools, engines)
            asked += len(tables) * len(engines) + len(tools)
        places, closed_tools = limited[agent.owner_user_id]
        columns = [(ref, engine, column) for ref, engine in places
                   for column in tables[ref].columns or [None]]
        asked += 2 * len(columns) + len(closed_tools)
        if asked > MOST_QUESTIONS:
            return found, done
        found += _compare(bank_id, agent, owner, columns, closed_tools, tables)
    return found, len(agents)


def _limits_of(bank_id: Optional[UUID], owner: str, tables: Dict[str, TableFacts], tools: List[str],
               engines: List[str]) -> Tuple[List[Tuple[str, str]], List[str]]:
    """Where the owner is limited at all. Everywhere else no agent can reach more."""
    places = [(ref, engine) for ref in tables for engine in engines]
    answers = policyd.ask(
        bank_id, [_ask_as(owner, table=ref, engine=engine, columns=tables[ref].columns) for ref, engine in places]
        + [_ask_as(owner, tool=t) for t in tools], "access")
    of_tables, of_tools = answers[:len(places)], answers[len(places):]
    return ([p for p, a in zip(places, of_tables) if a["decision"] != "allow"],
            [t for t, a in zip(tools, of_tools) if a["decision"] == "deny"])


def _compare(bank_id: Optional[UUID], agent: Agent, owner: str, columns: List[Tuple[str, str, Optional[str]]],
             closed_tools: List[str], tables: Dict[str, TableFacts]) -> List[Found]:
    who = f"agent:{agent.external_subject}"

    def questions(name: str) -> List[Question]:
        return [_ask_as(name, table=ref, engine=engine, columns=[column] if column else None)
                for ref, engine, column in columns]

    answers = policyd.ask(
        bank_id, questions(who) + questions(owner) + [_ask_as(who, tool=t) for t in closed_tools], "access")
    n = len(columns)
    reach: Dict[Tuple[str, Optional[str]], Dict[str, Any]] = {}
    severe = False
    for (ref, engine, column), theirs, owners in zip(columns, answers[:n], answers[n:2 * n]):
        more = _reaches_more(theirs, owners)
        if more and (ref, column) not in reach:
            reach[ref, column] = {"table": ref, "column": column, "more": more, "engine": engine}
            severe = severe or column is None or tables[ref].limited(column)
    more_tools = [t for t, a in zip(closed_tools, answers[2 * n:]) if a["decision"] != "deny"]
    if not reach and not more_tools:
        return []
    parts = []
    if reach:
        count = len({ref for ref, _ in reach})
        parts.append(f"{count} table{'s' * (count != 1)}")
    if more_tools:
        parts.append(f"{len(more_tools)} tool{'s' * (len(more_tools) != 1)}")
    return [Found(kind="reaches_more_than_owner", severity="high" if severe else "medium", subject=who,
                  title=f"{agent.name} reaches more than its owner in {' and '.join(parts)}",
                  detail={"agent_id": str(agent.agent_id), "owner": str(agent.owner_user_id),
                          "columns": shorten(list(reach.values())), "tools": shorten(more_tools)})]


def _reaches_more(agent: Answer, owner: Answer) -> Optional[str]:
    """How the agent's view of one column is wider than the owner's, or None."""
    if agent["decision"] == "deny":
        return None
    if owner["decision"] == "deny":
        return "the owner may not read it"
    theirs = {m["type"] for m in agent.get("masks") or []}
    owners = {m["type"] for m in owner.get("masks") or []}
    if owners and not theirs:
        return "the owner sees it masked"
    if owners.intersection(FULL_MASKS) and not theirs.intersection(FULL_MASKS):
        return "the owner sees it hidden, the agent sees part of it"
    rows = {f["expression"] for f in owner.get("row_filters") or []}
    if rows - {f["expression"] for f in agent.get("row_filters") or []}:
        return "the owner sees only some rows"
    return None


def _unused_grants(db: Session, bank_id: Optional[UUID], policies: List[Policy]) -> List[Found]:
    since = datetime.now(timezone.utc) - timedelta(days=UNUSED_DAYS)
    grants = [p for p in policies if (p.rule or {}).get("effect") == "allow" and p.updated_at < since]
    if not grants:
        return []
    # Without a single decision the gateways were not in use, so "unused" would mean nothing.
    recent = mine(db.query(QueryDecision), QueryDecision, bank_id).filter(
        QueryDecision.module == "access", QueryDecision.minute >= since)
    if recent.first() is None:
        return []
    used = {row[0] for row in recent.filter(QueryDecision.decision == "allow", QueryDecision.policy_id.isnot(None))
            .with_entities(QueryDecision.policy_id).group_by(QueryDecision.policy_id)
            .having(func.sum(QueryDecision.count) > 0)}
    return [Found(kind="unused_grant", severity="low", subject=f"policy:{p.policy_id}",
                  title=f"\"{p.name}\" allows access that nobody used for {UNUSED_DAYS} days",
                  detail={"policy_id": str(p.policy_id), "mode": p.mode, "subjects": shorten(p.scope.get("subjects") or []),
                          "tables": shorten(p.scope.get("tables") or []), "tools": shorten(p.scope.get("tools") or [])})
            for p in grants if p.policy_id not in used]
