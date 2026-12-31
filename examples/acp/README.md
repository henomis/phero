# ACP coding agent

A small coding agent for editors and other clients of the [Agent Client Protocol](https://agentclientprotocol.com) (ACP). The client starts it and talks to it on stdin and stdout.

What it shows:

- **`acp`**: a factory that makes one agent per session, in the session's directory. The client gets the text, the tool calls, the diffs and the context window in use.
- **`tool/permission`**: the policy is installed on every tool. `read`, `glob` and `grep` run without asking, as do `bash_output` and `kill_shell`, which only handle background commands you allowed. Every command and every change to a file is asked in the client.
- **`tool/file`**: read, write, edit, glob and grep, confined to the session's directory. A file that the model has not read, or that changed since, for example in the editor, cannot be edited or overwritten.
- **`tool/bash`**: commands start in the session's directory, and do not get variables such as `OPENAI_API_KEY` in their environment. Background commands are killed when the session ends.
- **`acp.WithStore`**: conversations are saved, so the client can load them after a restart.

MCP servers that the client configures (stdio only) are started by the `acp` package, and their tools are asked too.

## Run

```bash
go install ./examples/acp   # installs a binary named acp in $(go env GOPATH)/bin
```

A client starts it, not you. In [Zed](https://zed.dev/docs/ai/external-agents#custom-agents), add it to `settings.json`:

```json
{
  "agent_servers": {
    "phero": {
      "type": "custom",
      "command": "/home/you/go/bin/acp",
      "args": [],
      "env": {
        "OPENAI_API_KEY": "your_key",
        "OPENAI_MODEL": "gpt-4o-mini"
      }
    }
  }
}
```

The agent reads the same variables as the other examples:

| Variable | Meaning |
|----------|---------|
| `OPENAI_API_KEY` | the provider's key |
| `OPENAI_BASE_URL` | an OpenAI-compatible server; Ollama on localhost when neither this nor the key is set |
| `OPENAI_MODEL` | the model, which must support tool calls |

Pass `"args": ["-context", "32000"]` for a model whose context window is not 100,000 tokens: the agent compacts the conversation at 80% of it, and the client shows how much is in use.

Logs go to stderr, because stdout carries the protocol. In Zed, `dev: open acp logs` shows the messages.

## Saved conversations

They are in `phero-acp/sessions` in your cache directory (`~/.cache` on Linux), readable only by you but not encrypted. They hold file contents and command output. Nothing deletes them: remove the files you no longer want. What you always allowed is not saved.

## Safety

An allowed command is **not sandboxed**: it runs on this machine with your rights, and can reach your files, the network and this agent's own environment, API key included. The question is the only guard, so read the command before you allow it. "Always allow" covers what the option names until the session ends: each command of the line, or every later change to that file.

[`examples/coding-agent`](../coding-agent/) runs its commands in a bubblewrap sandbox. To do the same here, pass `bash.WithRunner` to `bash.New`. See "Running a coding agent safely" in the tool docs (`web/docs/tool.html#coding-agent-safety`).
