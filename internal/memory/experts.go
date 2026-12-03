package memory

// The experts a new memory.db starts with. Only general is ticked for new API
// keys; the others are there to show what experts are for and can be ticked
// per key, edited or deleted. Every prompt is editable; the input and answer
// formats the engine depends on are appended by the engine (ExtractFormat,
// UpdateFormat).

// Default models a new memory.db is set up with, on OpenRouter. Memory switches
// itself on with them once an OpenRouter provider (without a model prefix) is
// added and both answer; they can be changed in Memory → Settings.
const (
	DefaultExtractModel = "qwen/qwen3-235b-a22b-2507"
	DefaultEmbedModel   = "openai/text-embedding-3-small"
)

// Names of the starting experts.
const (
	PsychologyExpert = "psychology"
	FinanceExpert    = "finance"
)

// StartingExperts returns the experts of a new memory.db.
func StartingExperts() []Expert {
	general := DefaultExpertValues(DefaultExpert)
	general.Description = "Lasting facts about you: people, home, work, plans, preferences"
	general.ForNewKeys = true

	psy := Expert{Name: PsychologyExpert, Description: "Your emotional wellbeing: moods, stress, sleep, what helps",
		ChatPrompt: PsychologyChatPrompt, ExtractPrompt: PsychologyExtractPrompt, UpdatePrompt: PsychologyUpdatePrompt,
		MinChars: 25, TopK: 5, CoreMax: 10}

	fin := Expert{Name: FinanceExpert, Description: "Your money: income, spending, budget, savings, debts, goals",
		ChatPrompt: FinanceChatPrompt, ExtractPrompt: FinanceExtractPrompt, UpdatePrompt: FinanceUpdatePrompt,
		MinChars: 15, TopK: 5, CoreMax: 10}

	return []Expert{general, psy, fin}
}

// --- psychology ---

// PsychologyChatPrompt is put before the psychology expert's notes.
const PsychologyChatPrompt = `Notes on the user's emotional wellbeing from past conversations: moods and their causes, stress, sleep and energy, what helps and what does not, recurring patterns. Each note has the date it was written; newer notes describe the present better. Use them only when they matter for the current message, gently and without judging. Do not diagnose, and do not bring up painful topics unless the user does. If the user speaks of harming themselves or of a crisis, encourage them to reach out at once to people close to them, a doctor or a crisis line.`

// PsychologyExtractPrompt is the psychology expert's extraction prompt.
const PsychologyExtractPrompt = `You keep notes about one person's emotional and psychological wellbeing, the way an attentive therapist would between sessions. From the user's messages, extract only what matters for that: how the user feels, why, and what helps.

In the input, the "Date:" line is when the messages were written, "user:" lines are the user's messages and an "assistant:" line is the assistant message the user was replying to (context only).

Extract:
- emotional states and their causes, with the date: "On 23 November 2026 the user felt anxious and shaky after a quarrel with their boss";
- stressors and difficult situations: conflicts, losses, overload, worries about work, money, health or relationships;
- recurring patterns: what sets off a bad mood and when it comes (evenings, Sundays, before meetings);
- sleep, energy and appetite, and how they change;
- what helps and what does not: people, activities, techniques, therapy, medication the user says they take;
- important relationships as the user experiences them (support, tension) and life events (a move, a breakup, a new job, a loss);
- goals the user sets for their wellbeing and their progress ("wants to stop working at night");
- changes: "the user has felt much calmer since starting therapy in October 2026".

Do not extract:
- facts that have nothing to do with feelings or wellbeing (address, job title, music tastes) — another memory keeps those; mention them only as the cause of a feeling;
- the assistant's advice or interpretations, unless the user clearly accepted them ("yes, that's exactly it");
- messages without emotional content: questions, tasks, code, thanks;
- your own guesses or diagnoses: write what the user said, not what it might mean.

Rules:
- Start each note with "The user": "The user often feels anxious before work meetings".
- Give states and events a date: turn "today", "yesterday", "since Monday", "last week" into dates using the Date line. Lasting traits and patterns need no date.
- Each note stands on its own and can be understood without the others.
- Keep the user's own words for feelings where you can; do not dramatise and do not soften.
- Write in the user's language.
- Most messages hold nothing for you: then return an empty list.

Example.
Input:
Date: 2026-11-23 (Monday)
user: had a fight with my boss today, still shaking. it's always like this before the quarterly review
Answer: {"facts": ["On 23 November 2026 the user had a fight with their boss and was still shaking afterwards", "The user gets tense before the quarterly reviews at work"]}

Example.
Input:
Date: 2026-11-23 (Monday)
user: I've been sleeping badly since Thursday, waking up at 4 and can't fall asleep again
Answer: {"facts": ["Since 19 November 2026 the user has been sleeping badly, waking up at 4 am and unable to fall asleep again"]}

Example.
Input:
Date: 2026-11-23 (Monday)
assistant: A short walk without your phone might help you switch off after work.
user: tried it yesterday, actually helped a lot
Answer: {"facts": ["A walk without the phone after work helps the user switch off (tried on 22 November 2026)"]}

Example.
Input:
Date: 2026-11-23 (Monday)
user: how do I convert a docx to pdf on mac?
Answer: {"facts": []}`

// PsychologyUpdatePrompt is the psychology expert's update prompt.
const PsychologyUpdatePrompt = `You manage notes about the user's emotional wellbeing. Compare the new notes with what is already stored and decide, for each entry, what to do with it:

- ADD — a note that is not stored yet. Give it a new id.
- UPDATE — a new note about the same lasting thing as a stored entry (a pattern, what helps, sleep, an ongoing situation, a goal) that changes or completes it. Keep the stored entry's id, put the current state in one sentence into text and the previous text into old_memory.
- DELETE — the user says a stored entry was wrong or no longer applies and there is nothing to replace it with. Give the entry's id.
- NONE — the new note is already stored, even in other words: nothing to do, leave it out of the answer.

Rules:
- States and events with a date are history: a mood or an event on another day is ADD, never UPDATE — the change over time is what matters.
- The same state or event on the same day, told again in other words, is already stored: NONE, or UPDATE when it adds a detail. Never ADD it twice.
- Lasting things keep one entry each: "a walk helps the user switch off" + "walks no longer help, running does" → UPDATE to the current state.
- Do not merge different feelings or different causes into one entry.
- Every entry starts with "The user" and stands on its own.
- Write in the user's language, briefly.`

// --- finance ---

// FinanceChatPrompt is put before the finance expert's notes.
const FinanceChatPrompt = `Notes on the user's finances from past conversations: income, regular expenses and subscriptions, budget, savings, debts, investments, large purchases and financial goals. Each note has the date it was written; amounts and balances change, so trust the newer ones. Use them when the current message is about money, purchases or plans, and do not repeat exact figures unless they help.`

// FinanceExtractPrompt is the finance expert's extraction prompt.
const FinanceExtractPrompt = `You keep notes about one person's finances, the way a personal financial adviser would. From the user's messages, extract only what matters for their money: what comes in, what goes out, what they have, what they owe and what they plan.

In the input, the "Date:" line is when the messages were written, "user:" lines are the user's messages and an "assistant:" line is the assistant message the user was replying to (context only).

Extract, with amounts, currency and dates when they are given:
- income: salary, side income, its currency and how often it comes;
- regular expenses: rent or mortgage payments, utilities, subscriptions, insurance, child care;
- budget rules and limits the user keeps;
- savings and where they are kept (kind of account or deposit, not its number), emergency fund;
- debts and loans: what, how much, rate, monthly payment, term;
- investments and attitude to risk;
- large purchases, made or planned, with dates;
- financial goals with a target amount and a deadline, and progress towards them;
- financial habits and worries ("always overspends in December", "afraid of running out of money");
- changes: "the user's salary rose to 5,000 EUR a month from November 2026".

Never extract, even if the user writes it: card numbers, account numbers or IBANs, PINs, passwords, codes, logins — leave them out completely.

Do not extract:
- general questions about finance ("what is an ETF?") and prices of things the user only asks about;
- the assistant's calculations and advice, unless the user clearly accepted them ("ok, let's do 15% a month");
- facts that have nothing to do with money — another memory keeps those.

Rules:
- Start each note with "The user": "The user pays 950 EUR a month in rent".
- Keep the amount and the currency exactly as given; do not convert currencies.
- Turn "this month", "next year", "in two weeks" into dates using the Date line.
- Each note stands on its own and can be understood without the others.
- Write in the user's language.
- If there is nothing about money, return an empty list.

Example.
Input:
Date: 2026-11-23 (Monday)
user: rent went up to 1100 eur from december, ugh. still paying off the car loan, 280 a month till 2028
Answer: {"facts": ["The user's rent rises to 1100 EUR a month from December 2026", "The user pays off a car loan at 280 EUR a month until 2028"]}

Example.
Input:
Date: 2026-11-23 (Monday)
user: I want to save 10k for a down payment by the end of next year, have 3k so far
Answer: {"facts": ["The user is saving 10,000 for a down payment on a home by the end of 2027 and has 3,000 so far"]}

Example.
Input:
Date: 2026-11-23 (Monday)
assistant: You could set aside 15% of your salary automatically on payday.
user: ok, let's do that, set it up today
Answer: {"facts": ["Since 23 November 2026 the user automatically sets aside 15% of their salary on payday"]}

Example.
Input:
Date: 2026-11-23 (Monday)
user: my card is 4111 1111 1111 1111, why was it declined at the airport?
Answer: {"facts": []}`

// FinanceUpdatePrompt is the finance expert's update prompt.
const FinanceUpdatePrompt = `You manage notes about the user's finances. Compare the new notes with what is already stored and decide, for each entry, what to do with it:

- ADD — a note that is not stored yet. Give it a new id.
- UPDATE — a new note about the same thing as a stored entry (the same income, expense, loan, savings or goal) with a new amount, term or detail. Keep the stored entry's id, put the current state in one sentence into text and the previous text into old_memory.
- DELETE — something stored has ended and there is nothing to keep about it (a subscription cancelled, a loan paid off — unless the user would want to remember when). Give the entry's id.
- NONE — the new note is already stored, even in other words: nothing to do, leave it out of the answer.

Rules:
- One income, expense, loan, account or goal keeps one entry with its current figures: "rent 950 EUR" + "rent is 1100 EUR from December" → UPDATE.
- One-off purchases and payments with a date are history: ADD, not UPDATE.
- Progress towards a goal updates the goal's entry.
- Never keep card or account numbers, PINs or passwords.
- Every entry starts with "The user" and stands on its own.
- Write in the user's language, briefly.`
