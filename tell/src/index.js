// Where box tell's notes go (#875): anyone can send one, and only the holder of READ_TOKEN can
// read or delete them. README.md has the routes, the limits and how to deploy it.

import { DurableObject } from "cloudflare:workers";
import { Notes } from "./notes.js";
import { makeWorker } from "./worker.js";

export class Inbox extends DurableObject {
  constructor(ctx, env) {
    super(ctx, env);
    this.notes = new Notes(ctx.storage.sql);
  }

  add(note) {
    return this.notes.add(note);
  }

  list(after) {
    return this.notes.list(after);
  }

  deleteThrough(id) {
    return this.notes.deleteThrough(id);
  }
}

export default makeWorker();
