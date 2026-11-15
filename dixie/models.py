from __future__ import annotations

from dataclasses import dataclass, field
from datetime import datetime
from enum import StrEnum


class TaskStatus(StrEnum):
    BACKLOG = "backlog"
    IN_PROGRESS = "in_progress"
    REVIEW = "review"
    DONE = "done"

    @property
    def label(self) -> str:
        return {"backlog": "Backlog", "in_progress": "In Progress", "review": "Review", "done": "Done"}[self.value]

    def next(self) -> "TaskStatus":
        order = list(TaskStatus)
        return order[min(order.index(self) + 1, len(order) - 1)]

    def prev(self) -> "TaskStatus":
        order = list(TaskStatus)
        return order[max(order.index(self) - 1, 0)]


class AgentState(StrEnum):
    IDLE = "idle"
    RUNNING = "running"
    ERROR = "error"


@dataclass
class Agent:
    id: int
    name: str
    model: str | None  # None -> use global default
    system_prompt: str
    temperature: float = 0.7
    use_rag: bool = True
    state: AgentState = AgentState.IDLE
    created_at: datetime | None = None
    tools: list[str] = field(default_factory=list)


@dataclass
class ModelAlias:
    alias: str
    model: str
    api_base: str | None = None   # literal URL or "env:VAR"
    description: str = ""
    tool_mode: str = "native"     # native = OpenAI tools API; json = schema-constrained JSON actions
    price_in: float | None = None   # USD per 1M input tokens, for cost estimates
    price_out: float | None = None  # USD per 1M output tokens


@dataclass
class Task:
    id: int
    title: str
    description: str = ""
    status: TaskStatus = TaskStatus.BACKLOG
    agent_id: int | None = None
    agent_name: str | None = None
    result: str = ""
    position: int = 0
    created_at: datetime | None = None
    updated_at: datetime | None = None


@dataclass
class Document:
    id: int
    title: str
    source: str
    chunk_count: int = 0
    created_at: datetime | None = None
    tags: list[str] = field(default_factory=list)
    updated_at: datetime | None = None
    created_by: str | None = None
    kind: str = "text"               # pdf | epub | web | text | note
    author: str | None = None
    published: str | None = None
    url: str | None = None
    meta: dict = field(default_factory=dict)
    page_count: int = 0
    annotation_count: int = 0
    collection_id: int | None = None
    collection_name: str | None = None

    @property
    def year(self) -> str | None:
        import re
        m = re.search(r"\b(1[5-9]\d\d|20\d\d)\b", str(self.published or ""))
        return m.group(1) if m else None

    @property
    def citation(self) -> str:
        """'Hynek, The UFO Experience (1972)' for books; title, author, date otherwise."""
        if self.kind in ("pdf", "epub", "book") and self.author and self.year:
            return f"{self.author}, {self.title} ({self.year})"
        bits = [self.title]
        if self.author:
            bits.append(self.author)
        if self.published:
            bits.append(str(self.published)[:10])
        return ", ".join(bits)


COLLECTION_KINDS = ("records", "books", "research", "web", "mixed")


@dataclass
class Collection:
    id: int
    name: str
    slug: str
    kind: str = "records"
    description: str = ""
    source_url: str | None = None
    settings: dict = field(default_factory=dict)
    created_at: datetime | None = None
    updated_at: datetime | None = None
    # stats (filled by list_collections)
    documents: int = 0
    pages: int = 0
    bytes: int = 0
    media_seconds: float = 0.0
    annotations: int = 0
    entities: int = 0
    kinds: dict = field(default_factory=dict)


@dataclass
class Chunk:
    id: int
    document_id: int
    document_title: str
    idx: int
    content: str
    score: float = 0.0
    tags: list[str] = field(default_factory=list)
    page_label: str | None = None
    relevance: float | None = None    # reranker's 0-1 judgement, when one ran

    @property
    def where(self) -> str:
        if not self.page_label:
            return f"#{self.idx}"
        return f"p. {self.page_label}" if self.page_label.isdigit() else self.page_label


@dataclass
class Message:
    id: int
    conversation_id: int
    role: str
    content: str
    agent_id: int | None = None
    model: str | None = None
    created_at: datetime | None = None


@dataclass
class Conversation:
    id: int
    title: str
    created_at: datetime | None = None
    messages: list[Message] = field(default_factory=list)


@dataclass
class Integration:
    name: str
    base_url: str
    description: str = ""
    auth_header: str = "Authorization"
    auth_template: str = "Bearer {secret}"
    secret_name: str | None = None
    approval: str = "writes"          # always | writes | never
    docs_document_id: int | None = None
    created_at: datetime | None = None
    key_optional: bool = False        # the API works without a key (a key only raises rate limits)


@dataclass
class Annotation:
    id: int
    document_id: int
    page_idx: int = 0
    start_offset: int | None = None
    end_offset: int | None = None
    quote: str = ""
    note: str = ""
    kind: str = "highlight"          # highlight | note | question
    tags: list[str] = field(default_factory=list)
    created_by: str = "you"
    created_at: datetime | None = None
    updated_at: datetime | None = None
    document_title: str | None = None
    page_label: str | None = None
    score: float = 0.0
