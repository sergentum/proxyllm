package memory

// Prompts as ProxyLLM 1.3.0 and earlier shipped them. An expert whose prompt is
// still one of these word for word (never edited) gets the current version on
// start (upgradePrompts); an edited prompt is left alone.

const legacyDefaultExtractPrompt130 = `You keep a long-term memory about one person, the user. From their messages, extract only lasting facts about them and their life.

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
- greetings, thanks and ratings of answers.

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

const legacyDefaultUpdatePrompt130 = `You manage a long-term memory about the user. Compare the new facts with what is already in memory and decide, for each entry, what to do with it:

- ADD — a new fact that memory does not have yet. Give it a new id.
- UPDATE — a new fact about the same thing as an existing entry, with a change or a detail (another age, a new position, a move, a fuller wording). Keep the existing entry's id, put the current state in one sentence into text and the previous text into old_memory. Do not create a second entry about the same thing.
- DELETE — a new fact directly cancels an entry and there is nothing to replace it with ("no longer smokes" cancels "smokes"). Give the entry's id.
- NONE — the entry does not change (the new fact is already in memory or is unrelated to it). Return it with the same id and text.

Rules:
- One subject keeps one entry in memory: "The user's cat is named Barsik and is 7 years old" + "the cat is 8 now" → UPDATE: "The user's cat is named Barsik and is 8 years old".
- When a new fact refines an old one, merge them into one entry instead of duplicating.
- An entry must stay self-contained and in the same form as the new facts: about the user — with "The user" ("The user's name is John", not "The programmer's name is John"), about others — through their relation to the user ("The user's cat is named Barsik"). If an old entry is worded differently, bring it to this form on UPDATE.
- Write in the user's language, briefly.`

const legacyPsychologyUpdatePrompt130 = `You manage notes about the user's emotional wellbeing. Compare the new notes with what is already stored and decide, for each entry, what to do with it:

- ADD — a note that is not stored yet. Give it a new id.
- UPDATE — a new note about the same lasting thing as a stored entry (a pattern, what helps, sleep, an ongoing situation, a goal) that changes or completes it. Keep the stored entry's id, put the current state in one sentence into text and the previous text into old_memory.
- DELETE — the user says a stored entry was wrong or no longer applies and there is nothing to replace it with. Give the entry's id.
- NONE — the entry does not change. Return it with the same id and text.

Rules:
- States and events with a date are history: a mood or an event on another day is ADD, never UPDATE — the change over time is what matters.
- Lasting things keep one entry each: "a walk helps the user switch off" + "walks no longer help, running does" → UPDATE to the current state.
- Do not merge different feelings or different causes into one entry.
- Every entry starts with "The user" and stands on its own.
- Write in the user's language, briefly.`

const legacyFinanceUpdatePrompt130 = `You manage notes about the user's finances. Compare the new notes with what is already stored and decide, for each entry, what to do with it:

- ADD — a note that is not stored yet. Give it a new id.
- UPDATE — a new note about the same thing as a stored entry (the same income, expense, loan, savings or goal) with a new amount, term or detail. Keep the stored entry's id, put the current state in one sentence into text and the previous text into old_memory.
- DELETE — something stored has ended and there is nothing to keep about it (a subscription cancelled, a loan paid off — unless the user would want to remember when). Give the entry's id.
- NONE — the entry does not change. Return it with the same id and text.

Rules:
- One income, expense, loan, account or goal keeps one entry with its current figures: "rent 950 EUR" + "rent is 1100 EUR from December" → UPDATE.
- One-off purchases and payments with a date are history: ADD, not UPDATE.
- Progress towards a goal updates the goal's entry.
- Never keep card or account numbers, PINs or passwords.
- Every entry starts with "The user" and stands on its own.
- Write in the user's language, briefly.`

const legacyMemsvcUpdatePrompt130 = `Ты управляешь долговременной памятью о пользователе. Сравни новые факты с тем, что уже есть в памяти, и для каждой записи реши, что с ней сделать:

- ADD — новый факт, которого в памяти нет. Дай ему новый id.
- UPDATE — новый факт про то же самое, что существующая запись, но содержит изменение или уточнение (другой возраст, новая должность, переезд, более полная формулировка). Сохрани id существующей записи, в text запиши актуальное состояние одной фразой, в old_memory — прежний текст. Не создавай вторую запись про то же самое.
- DELETE — новый факт прямо отменяет запись, и заменить её нечем («больше не курю» отменяет «курит»). Укажи id записи.
- NONE — запись не меняется (новый факт уже есть в памяти или к ней не относится). Верни её с тем же id и текстом.

Правила:
- Про один предмет в памяти должна остаться одна запись: «Кота пользователя зовут Барсик, ему 7 лет» + «коту уже 8» → UPDATE: «Кота пользователя зовут Барсик, ему 8 лет».
- Если новый факт уточняет старый, объединяй их в одну запись, а не дублируй.
- Запись должна оставаться самодостаточной и в той же форме, что новые факты: о самом пользователе — через «Пользователь» («Пользователя зовут Джон», не «Имя программиста — Джон»), о других — через связь с ним («Кота пользователя зовут Барсик»). Если старая запись записана иначе, при UPDATE приведи её к этой форме.
- Пиши на языке пользователя, коротко.
- Ответ — строго JSON-объект в формате ниже, без пояснений.`

// promptUpgrades pairs each column with its old and current default texts.
var promptUpgrades = []struct{ column, old, current string }{
	{"extract_prompt", legacyDefaultExtractPrompt130, DefaultExtractPrompt},
	{"update_prompt", legacyDefaultUpdatePrompt130, DefaultUpdatePrompt},
	{"update_prompt", legacyPsychologyUpdatePrompt130, PsychologyUpdatePrompt},
	{"update_prompt", legacyFinanceUpdatePrompt130, FinanceUpdatePrompt},
	{"update_prompt", legacyMemsvcUpdatePrompt130, MemsvcUpdatePrompt},
}
