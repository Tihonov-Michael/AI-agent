---
name: notes
description: Create, find and update the user's Markdown notes in the notes/ folder. Use when the user asks to write down, find or change a note.
---

# Работа с заметками

1. Все заметки лежат в `notes/`, одна заметка = один файл `YYYY-MM-DD-короткое-название.md`.
2. Чтобы найти заметку, сначала вызови `list_dir` для `notes/`, потом читай подходящие файлы.
3. Новую заметку создавай через `write_file`, существующую меняй через `edit_file`.
4. В начале файла: заголовок `# Название` и дата на второй строке.
5. После действия скажи пользователю, какой файл создан или изменён.
