// A flood ends at these, whoever sends it. A refused note stays with its sender's box, which
// sends it again later, so a full or busy inbox delays notes and loses none.
export const MAX_PER_HOUR = 200;
export const MAX_KEPT = 5000;
export const PAGE = 100;

export class Notes {
  constructor(sql, now = () => new Date()) {
    this.sql = sql;
    this.now = now;
    // AUTOINCREMENT: an id is never used twice, so "everything after n" still works once the
    // notes up to n are deleted.
    sql.exec(`CREATE TABLE IF NOT EXISTS notes (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      at TEXT NOT NULL,
      note TEXT NOT NULL
    )`);
  }

  // The nth newest note, or undefined. Notes are only deleted from the oldest up, so ids have no
  // gaps, and one row looked up by its id answers each limit without a count, which would read
  // every row on every note.
  back(n) {
    const [{ last }] = this.sql.exec("SELECT COALESCE(MAX(id), 0) AS last FROM notes").toArray();
    return this.sql.exec("SELECT at FROM notes WHERE id = ?", last - n + 1).toArray()[0];
  }

  // Saves a note, or says why not: "busy" or "full".
  add(note) {
    const at = this.now();
    if (this.back(MAX_KEPT)) return "full";
    const nth = this.back(MAX_PER_HOUR);
    if (nth && at - new Date(nth.at) < 3600_000) return "busy";
    this.sql.exec("INSERT INTO notes (at, note) VALUES (?, ?)", at.toISOString(), JSON.stringify(note));
    return "ok";
  }

  // The oldest PAGE notes after an id, and whether the inbox is full.
  list(after) {
    const notes = this.sql
      .exec("SELECT id, at, note FROM notes WHERE id > ? ORDER BY id LIMIT ?", after, PAGE)
      .toArray()
      .map((row) => ({ id: row.id, at: row.at, ...JSON.parse(row.note) }));
    return { notes, full: Boolean(this.back(MAX_KEPT)) };
  }

  deleteThrough(id) {
    this.sql.exec("DELETE FROM notes WHERE id <= ?", id);
  }
}
