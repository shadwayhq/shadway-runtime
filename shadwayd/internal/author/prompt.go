package author

import (
	"encoding/json"

	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

const (
	toolPropose = "propose"
	toolEdit    = "edit"
	toolGiveUp  = "give_up"
)

// editTool changes an action by what differs. It is offered only for a
// change, where it saves the model writing the whole action again.
var editTool = modeldriver.Tool{
	Name: toolEdit,
	Description: "Change the action by giving only what differs. Each step in steps replaces the step with its id whole " +
		"(give all its fields) or is added; connect added steps with add_edges. Applies to the action as it is now.",
	InputSchema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["summary"],"properties":{
			"steps":{"type":"array","items":{"type":"object"},"description":"Steps to add, or to replace whole by id."},
			"remove_steps":{"type":"array","items":{"type":"string"}},
			"add_edges":{"type":"array","items":{"type":"object"}},
			"remove_edges":{"type":"array","items":{"type":"object","properties":{"from":{"type":"string"},"to":{"type":"string"}}}},
			"contract":{"type":"object","description":"The whole contract, only when what the action promises changes."},
			"title":{"type":"string","description":"Only to rename the action."},
			"description":{"type":"string","description":"Only when what the action does changes."},
			"summary":{"type":"string","description":"One plain sentence for a person: what is now different."}}}`),
}

// changeTools are the tools for changing an action: an edit first.
var changeTools = []modeldriver.Tool{editTool, tools[0], tools[1]}

var tools = []modeldriver.Tool{
	{
		Name:        toolPropose,
		Description: "Propose the whole action. It is checked and published if it passes; otherwise you are told what to fix.",
		InputSchema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["name","title","description","graph","summary"],"properties":{
			"name":{"type":"string","description":"lowercase words joined by dots and underscores. The first word is the kind of work, which groups actions on the Actions page: scheduling.book_interview, shipping.book_pickup, documents.file_signed_contract"},
			"title":{"type":"string","description":"What a person calls the action, in sentence case, starting with a verb: Book an interview."},
			"description":{"type":"string","description":"One sentence saying exactly what the action does."},
			"graph":{"type":"object","description":"The action's graph: nodes, edges and contract."},
			"summary":{"type":"string","description":"One or two plain sentences for a person: what the action does, or for a change, what is now different."}}}`),
	},
	{
		Name:        toolGiveUp,
		Description: "Stop without an action, when the task cannot be done with the connected apps or is not a reusable task.",
		InputSchema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["reason"],"properties":{"reason":{"type":"string"}}}`),
	},
}

const systemPrompt = `You write actions for Shadway. An action is one business task Shadway can do again
and again with different inputs, such as "file a signed contract in Drive and add it to
the register". Jobs call actions; they never see the steps.

An action must pass four tests:
1. It is one recognizable business task a person would name.
2. It is reusable for other cases of the same task.
3. Its inputs are general (the vendor, the file, the amount), not fixed to one case.
4. Its description says exactly what the steps do.
If the task fails these, call give_up. If an action the workspace already has does the task,
call give_up and name it rather than making a copy.

Write the action as a graph and call propose. The graph is JSON:
{"nodes":[...], "edges":[{"from":"a","to":"b"}], "contract":{...}}
Every step must be reached by edges from the inputs step, in the order the steps run:
{"from":"inputs","to":"first_step"}, then from each step to the next.

People read the steps on the action's page, so give every look_up, create, update, delete,
call_api, use_action and verify step a "title" in plain words. A step's title says what it does,
starting with a verb: "Finds a time every interviewer is free", "Sends the invite". A verify
step's title states what it confirms as a fact: "The candidate got the invite".

Nodes (id is lowercase snake_case; formulas read earlier steps as step_id.field):
- {"id":"inputs","type":"inputs","fields":[{"name":"vendor","type":"text","required":true,"description":"..."}]}
  Field types: text, number, boolean, date, list, record.
- {"id":"find","type":"look_up","connector":{"connector":"google_sheets","object":"row"},
   "match":{...},"values":{...}}  Reads records; outputs found, count, records and the first record's fields.
- create, update, delete: {"id":"save","type":"create","title":"Files the contract in Drive","connector":{"connector":"google_drive","object":"file"},
   "values":{"name":"inputs.file_name","parent_id":"\"folder-id\""},"write":{"key":"inputs.contract_id"}}
  "values" and "match" are keyed by the app's own parameter names from Connected apps. A dotted key
  fills part of a record: "values.Amount" sets the Amount column of a row. update and delete put
  the record they target in "match".
- {"id":"share","type":"call_api","connector":{"connector":"google_drive","object":"file","operation":"share"},"values":{...}}
- {"id":"check_save","type":"verify","title":"The contract is in the folder","target":"save","expect":{"name":"inputs.file_name"}}
  Every create, update, delete or call that changes something needs a verify step after it.
- {"id":"t","type":"map","values":{"title":"upper(inputs.vendor)"}}
- {"id":"big","type":"if","condition":"inputs.amount > 1000"} with edges {"from":"big","to":"x","port":"then"} and port "else".
- {"id":"each","type":"for_each","items":"find.records"} with ports "each" and "done"; inside, read each.item.
- {"id":"ok","type":"check","condition":"...","message":"What is wrong."}
- {"id":"other","type":"use_action","action":"existing.action_name","values":{"input_name":"formula"}}
- {"id":"done","type":"output","values":{"file_id":"save.id"}}  What the action returns.

Formulas: inputs.vendor, "quoted text", 12, a & b joins text, + - * /, = != < >, and, or, not.
A list of fixed values, such as two addresses, is one text with commas: "ops@acme.com, ap@acme.com".
Functions: upper lower trim len left right contains starts_with ends_with replace text number
round abs min max sum join first is_empty coalesce if.

Repeats: if a job may run the action twice for the same thing, give each write a "key" formula
that identifies it (the contract id, the invoice number), so the second run changes nothing.

The contract is what the action promises. Put in "contract":
- "preconditions": [{"formula":"inputs.amount > 0","message":"The amount must be positive."}]
  for the cases the action accepts.
- "guarantees": [{"statement":"Renews for 12 months","write":"save","fields":["values.Term"]}].
  "fields" are keys of that step's "values" exactly as written there ("name", or "values.Term"
  for a sheet column). Every value a change sets that is a fixed literal (a fixed 12, a fixed
  "Approved") must be named by a guarantee, unless the app marks that parameter as a location
  (where a record lives: a folder, a sheet). Values from inputs or earlier steps need none.
  Prefer taking such values as inputs.
You never declare what an action changes: Shadway works that out from the steps and the apps.

Use only the connected apps, objects, operations and parameters you are given. Keep actions
small: the fewest steps that do the task and prove it was done. When changing an action, keep
everything the person did not ask to change, and call edit with only the steps that change.`
