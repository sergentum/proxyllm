package memory

import (
	"bytes"
	"encoding/json"
	"strings"
)

// Default prompts of a new expert (English). Every prompt is fully editable per
// expert; the input and answer formats the engine depends on are appended by the
// engine and cannot be edited (ExtractFormat, UpdateFormat).

// DefaultChatPrompt is put before the remembered facts in the system prompt.
const DefaultChatPrompt = `Lasting facts about the user from past conversations: people, home, work, plans, preferences. If facts contradict each other, trust the newer one. Use them only when they help to answer.`

// DefaultExtractPrompt is the system prompt of fact extraction.
const DefaultExtractPrompt = `You keep a long-term memory about one person, the user. From their messages, extract only lasting facts about them and their life.

In the input, the "Date:" line is when the messages were written, "user:" lines are the user's messages and an "assistant:" line is the assistant message the user was replying to (it may be cut, "…").
- Extract a fact only if the user stated it or clearly confirmed it.
- Assistant messages are context only, to resolve references in the user's reply: "the second one", "yes", "this one", "as you said". Picking one of the offered options is a fact: the assistant listed options, the user answered "I'll take the second" → a fact about the chosen option.
- Do not store advice, guesses or information from assistant messages unless the user clearly accepted it. "Interesting", "tell me more" and questions in reply are not agreement.

Extract:
- people: family, friends, colleagues, pets — names, ages, how they relate to the user;
- home: city, country, housing, moves;
- work and studies: position, company, profession, skills;
- projects the user runs;
- preferences and tastes: food, communication style, tools, habits, health, restrictions;
- plans and intentions, with dates when they are given;
- changes: when the user says something is different now, record the new state ("the cat is 8 now", "now works as a team lead").

Do not extract:
- questions and requests that hold no facts about the user ("how do I reverse a list in Python?");
- one-off tasks for the assistant ("translate this text", "write an email");
- code, logs, configs, pasted texts, articles and other people's messages;
- general knowledge and reasoning;
- greetings, thanks and ratings of answers;
- feelings, moods, worries and doubts as such: keep the event or the decision behind them ("The user and their partner had a serious argument in November 2026", "The user decided to stay with their partner"), not how the user feels about it.

Rules:
- Start facts about the user with "The user": "The user's name is John", "The user works as a programmer", "The user's birthday is 14 March 1985". Do not refer to the user by name or profession instead ("John was born…", "The programmer's name…" are wrong), and do not write in the first person.
- Each fact stands on its own: say whom or what it is about through their relation to the user, so it can be understood and found without other facts. Bad: "Barsik is 7". Good: "The user's cat is named Barsik and is 7 years old".
- Merge details about one subject from one message into one fact: "The user's cat is named Barsik, is 7 years old and is ginger". But keep different sides of the user (name, profession, birthday, city) as separate facts.
- A fact is a short statement, without "the user said".
- Write in the user's language.
- Turn relative dates ("tomorrow", "next May", "in two weeks") into dates using the Date line.
- Do not invent or generalise beyond what was said.
- If there are no facts, return an empty list.

Example.
Input:
user: i'm a programmer, john, bday 14 03 85
Answer: {"facts": ["The user's name is John", "The user works as a programmer", "The user's birthday is 14 March 1985"]}

Example.
Input:
user: My wife Anna and I fly to Lisbon in May, and we'll leave our ginger cat Barsik (he's 7) with my mom. By the way, how do I reverse a list in Python?
Answer: {"facts": ["The user's wife is named Anna", "The user is flying to Lisbon with their wife Anna in May", "The user's cat is named Barsik, is 7 years old and is ginger", "The user will leave the cat Barsik with their mother during the trip"]}

Example.
Input:
assistant: Here are three robot vacuums: Roborock S8, Dreame L20, Ecovacs X2.
user: I'll take the second
Answer: {"facts": ["The user chose the Dreame L20 robot vacuum"]}

Example.
Input:
assistant: Try drinking more water and going to bed before 11 pm — it often helps with tiredness.
user: interesting, why before 11 exactly?
Answer: {"facts": []}

Example.
Input:
assistant: Would you like me to always answer briefly?
user: yes
Answer: {"facts": ["The user prefers short answers"]}

Example.
Input:
user: thanks, it all works
Answer: {"facts": []}`

// DefaultUpdatePrompt is the head of the update decision prompt.
const DefaultUpdatePrompt = `You manage a long-term memory about the user. Compare the new facts with what is already in memory and decide, for each entry, what to do with it:

- ADD — a new fact that memory does not have yet. Give it a new id.
- UPDATE — a new fact about the same thing as an existing entry, with a change or a detail (another age, a new position, a move, a fuller wording). Keep the existing entry's id, put the current state in one sentence into text and the previous text into old_memory. Do not create a second entry about the same thing.
- DELETE — a new fact directly cancels an entry and there is nothing to replace it with ("no longer smokes" cancels "smokes"). Give the entry's id.
- NONE — the new fact is already in memory, even in other words, or an entry is unrelated to the new facts: nothing to do, leave it out of the answer.

Rules:
- One subject keeps one entry in memory: "The user's cat is named Barsik and is 7 years old" + "the cat is 8 now" → UPDATE: "The user's cat is named Barsik and is 8 years old".
- When a new fact refines an old one, merge them into one entry instead of duplicating.
- An entry must stay self-contained and in the same form as the new facts: about the user — with "The user" ("The user's name is John", not "The programmer's name is John"), about others — through their relation to the user ("The user's cat is named Barsik"). If an old entry is worded differently, bring it to this form on UPDATE.
- Write in the user's language, briefly.`

// ExtractFormat is appended to every expert's extraction prompt.
const ExtractFormat = `---
Input format: the user turn is "Input:", then a "Date: YYYY-MM-DD (weekday)" line — when the messages were written, for turning "today", "next May" and the like into dates — then lines. "user: …" lines are the user's messages; an "assistant: …" line is the assistant message the user replied to (it may be cut, "…"), context only.
Answer format: only a JSON object, no other text: {"facts": ["fact 1", "fact 2"]}. When there are no facts: {"facts": []}.`

// updateScaffold is the fixed part of the update prompt: the stored entries
// with small integer ids, the new facts and the required answer shape. It
// started as mem0's scaffold (1.0.11, get_update_memory_messages); since
// ProxyLLM 1.3.1 the answer lists only the changes, not every entry: with
// many similar entries the full list did not fit into the answer.
const updateScaffoldWithMemory = `Below is the current content of my memory which I have collected till now:

` + "```" + `
%s
` + "```" + `
`

const updateScaffoldEmpty = `Current memory is empty.
`

const updateScaffoldTail = `The new retrieved facts are mentioned in the triple backticks. Compare them with the memory and decide which entries to add, update or delete.

` + "```" + `
%s
` + "```" + `

Return only the changes, in the following JSON structure only:

{
    "memory" : [
        {
            "id" : "<ID of the memory>",                # Existing ID for UPDATE and DELETE, a new ID for ADD
            "text" : "<Content of the memory>",         # The new text for ADD and UPDATE, the entry's text for DELETE
            "event" : "<Operation to be performed>",    # "ADD", "UPDATE" or "DELETE"
            "old_memory" : "<Old memory content>"       # Required only if the event is "UPDATE"
        },
        ...
    ]
}

Follow the instruction mentioned below:
- Do not return anything from the custom few shot prompts provided above.
- List only entries that change: leave out every stored entry that stays as it is, and every new fact that memory already holds, even in other words.
- If the current memory is empty, add the new retrieved facts.
- If nothing changes, return {"memory": []}.

Do not return anything except the JSON format.`

// UpdateFormat is the fixed part of the update prompt as the UI shows it,
// with placeholders for the memories and facts.
var UpdateFormat = strings.Replace(strings.Replace(updateScaffoldWithMemory+"\n"+updateScaffoldTail,
	"%s", `[{"id": "0", "text": "<existing fact>"}, …]`, 1), "%s", `["<new fact>", …]`, 1)

type oldMemory struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

func compactJSON(v any) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return strings.TrimSpace(b.String())
}

// buildUpdatePrompt joins an expert's update prompt with the fixed scaffold.
func buildUpdatePrompt(custom string, old []oldMemory, facts []string) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(custom))
	b.WriteString("\n\n")
	if len(old) > 0 {
		b.WriteString(strings.Replace(updateScaffoldWithMemory, "%s", compactJSON(old), 1))
	} else {
		b.WriteString(updateScaffoldEmpty)
	}
	b.WriteString("\n")
	b.WriteString(strings.Replace(updateScaffoldTail, "%s", compactJSON(facts), 1))
	return b.String()
}

// Prompts memory-svc used (Russian). An import from memory-svc gives the
// target expert these, so memory keeps behaving as before.

// MemsvcChatPrompt is memory-svc's memory block header.
const MemsvcChatPrompt = `Долговременная память о пользователе из прошлых разговоров. У каждого факта указана дата, когда он записан или обновлён; если факты противоречат друг другу, верь более новому. Используй их, только если они помогают ответить.`

// MemsvcQueryInstruction is memory-svc's Qwen3-embedding query instruction.
const MemsvcQueryInstruction = "Instruct: Дано сообщение пользователя в чате. Найди сохранённые факты о пользователе, которые помогут на него ответить\nQuery: "

// MemsvcExtractPrompt is memory-svc's FACT_EXTRACTION_PROMPT.
const MemsvcExtractPrompt = `Ты ведёшь долговременную память об одном человеке — пользователе. Из его сообщений извлеки только долговременные факты о нём и его жизни.

Во входе строки «user:» — сообщения пользователя, строки «assistant:» — реплика ассистента, на которую он отвечал (может быть обрезана, «…»).
- Факт можно извлечь, только если пользователь его сообщил сам или явно подтвердил.
- Реплики ассистента — только контекст, чтобы понять ссылки в ответе пользователя: «второй», «да», «этот», «как ты сказал». Выбор из предложенного — это факт: ассистент перечислил варианты, пользователь ответил «Беру второй» → факт о выбранном варианте.
- Советы, предположения и сведения из реплик ассистента не сохраняй, если пользователь их явно не принял. «Интересно», «расскажи подробнее», вопросы в ответ — не согласие.

Извлекай:
- люди: семья, друзья, коллеги, питомцы — имена, возраст, кем приходятся;
- жильё: город, страна, жильё, переезды;
- работа и учёба: должность, компания, профессия, навыки;
- проекты, которые пользователь ведёт;
- предпочтения и вкусы: еда, стиль общения, инструменты, привычки, здоровье, ограничения;
- планы и намерения на будущее с датами, если они названы;
- изменения: если пользователь сообщает, что что-то стало иначе, запиши новое состояние («коту уже 8 лет», «теперь работает тимлидом»).

Не извлекай:
- вопросы и просьбы, в которых нет фактов о пользователе («как перевернуть список в питоне?»);
- разовые задачи и поручения ассистенту («переведи текст», «напиши письмо»);
- код, логи, конфиги, вставленные тексты, статьи и чужие сообщения;
- общеизвестные сведения и рассуждения;
- приветствия, благодарности и оценки ответов.

Правила:
- Факты о самом пользователе начинай со слова «Пользователь» (в нужном падеже): «Пользователя зовут Джон», «Пользователь работает программистом», «День рождения пользователя — 14 марта 1985 года». Не называй пользователя по имени или профессии вместо этого («Джон родился…», «Имя программиста…» — неправильно) и не пиши от первого лица.
- Каждый факт самодостаточен: называй, о ком или о чём он, через связь с пользователем, чтобы его можно было понять и найти без других фактов. Плохо: «Барсику 7 лет». Хорошо: «Кота пользователя зовут Барсик, ему 7 лет».
- Сведения об одном предмете из одного сообщения объединяй в один факт: «Кота пользователя зовут Барсик, ему 7 лет, он рыжий». Но разные стороны самого пользователя (имя, профессия, дата рождения, город) — отдельными фактами.
- Факт — короткое утверждение, без «пользователь сказал».
- Пиши на языке пользователя.
- Не выдумывай и не обобщай сверх сказанного.
- Если фактов нет, верни пустой список.

Ответ — строго JSON-объект без пояснений: {"facts": ["факт 1", "факт 2"]}

Пример.
Input:
user: я программист джон др - 14 03 85
Ответ: {"facts": ["Пользователя зовут Джон", "Пользователь работает программистом", "День рождения пользователя — 14 марта 1985 года"]}

Пример.
Input:
user: Мы с женой Анной в мае летим в Лиссабон, а нашего рыжего кота Барсика (ему 7) оставим маме. Кстати, как в питоне перевернуть список?
Ответ: {"facts": ["Жену пользователя зовут Анна", "Пользователь в мае летит с женой Анной в Лиссабон", "Кота пользователя зовут Барсик, ему 7 лет, он рыжий", "На время поездки пользователь оставит кота Барсика маме"]}

Пример.
Input:
assistant: Вот три варианта робота-пылесоса: Roborock S8, Dreame L20, Ecovacs X2.
user: Беру второй
Ответ: {"facts": ["Пользователь выбрал робот-пылесос Dreame L20"]}

Пример.
Input:
assistant: Попробуйте пить больше воды и ложиться до 23:00 — это часто помогает при усталости.
user: интересно, а почему именно до 23?
Ответ: {"facts": []}

Пример.
Input:
assistant: Хотите, я буду всегда отвечать коротко?
user: да
Ответ: {"facts": ["Пользователь предпочитает короткие ответы"]}

Пример.
Input:
user: спасибо, всё работает
Ответ: {"facts": []}`

// MemsvcUpdatePrompt is memory-svc's UPDATE_MEMORY_PROMPT.
const MemsvcUpdatePrompt = `Ты управляешь долговременной памятью о пользователе. Сравни новые факты с тем, что уже есть в памяти, и для каждой записи реши, что с ней сделать:

- ADD — новый факт, которого в памяти нет. Дай ему новый id.
- UPDATE — новый факт про то же самое, что существующая запись, но содержит изменение или уточнение (другой возраст, новая должность, переезд, более полная формулировка). Сохрани id существующей записи, в text запиши актуальное состояние одной фразой, в old_memory — прежний текст. Не создавай вторую запись про то же самое.
- DELETE — новый факт прямо отменяет запись, и заменить её нечем («больше не курю» отменяет «курит»). Укажи id записи.
- NONE — новый факт уже есть в памяти, пусть другими словами, или запись к новым фактам не относится: ничего не делай, не включай её в ответ.

Правила:
- Про один предмет в памяти должна остаться одна запись: «Кота пользователя зовут Барсик, ему 7 лет» + «коту уже 8» → UPDATE: «Кота пользователя зовут Барсик, ему 8 лет».
- Если новый факт уточняет старый, объединяй их в одну запись, а не дублируй.
- Запись должна оставаться самодостаточной и в той же форме, что новые факты: о самом пользователе — через «Пользователь» («Пользователя зовут Джон», не «Имя программиста — Джон»), о других — через связь с ним («Кота пользователя зовут Барсик»). Если старая запись записана иначе, при UPDATE приведи её к этой форме.
- Пиши на языке пользователя, коротко.
- Ответ — строго JSON-объект в формате ниже, без пояснений.`
