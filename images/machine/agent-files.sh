#!/bin/bash
# Что образ агента добавил поверх box-base — для образа машины (см. Dockerfile.tmpl).
#   agent-files.sh list           описать файлы box-base (в стадии из box-base)
#   agent-files.sh copy LIST OUT  скопировать в OUT файлы и папки, которых нет в LIST или
#                                 которые отличаются (в стадии из образа агента)
# Файл описывают путь, тип, размер, время изменения, права и цель ссылки. Слои box-base в
# образе агента те же, поэтому его файлы совпадают с описанием, а всё прочее — от агента.
# Сравнение по описанию, а не по содержимому: так не нужно копировать box-base в стадию
# агента, а сборщику Docker без BuildKit не нужен RUN --mount.
set -euo pipefail

dirs=(/usr/local/lib/node_modules /usr/local/bin /etc/box/entry.d /home/agent)
# Вне dirs описание тоже снимается — с пометкой outside, без копирования: если образ агента
# поменял что-то там (apt install, файл в /opt), в машину это не попадёт, и copy об этом
# громко предупреждает. Служебное сборки и сами файлы этого скрипта (/box-*) не в счёт.
skip=(/proc /sys /dev /run /tmp /var/tmp /var/cache /var/log /root /etc/hostname /etc/hosts /etc/resolv.conf)

list() {
	{
		for d in "${dirs[@]}"; do
			if [ -d "$d" ]; then
				# Размер и время папки меняются вместе с содержимым: у папок сравниваются права.
				find "$d" -mindepth 1 \( -type d -printf '%p\td\t-\t-\t%m\t\n' \) \
					-o -printf '%p\t%y\t%s\t%T@\t%m\t%l\n'
			fi
		done
		outside
	} | LC_ALL=C sort
}

outside() {
	local prune=() p
	for p in "${skip[@]}" "${dirs[@]}"; do
		prune+=(-path "$p" -prune -o)
	done
	find / -xdev "${prune[@]}" -path '/box-*' -prune -o \
		\( -type d -printf 'outside\t%p\td\t-\t-\t%m\t\n' \) -o -printf 'outside\t%p\t%y\t%s\t%T@\t%m\t%l\n'
}

# Жёсткие ссылки внутри дерева становятся символическими (кроме первой). claude-code ставит
# свой бинарник (370 МБ) жёсткой ссылкой, а COPY в Docker без BuildKit ссылки не сохраняет:
# бинарник попал бы в образ дважды.
unlink_hard() {
	local inode path prev='' first=''
	while IFS=$'\t' read -r inode path; do
		if [ "$inode" = "$prev" ]; then
			ln -sfr "$first" "$path"
		else
			prev=$inode first=$path
		fi
	done < <(find "$1" -type f -links +1 -printf '%i\t%p\n' | LC_ALL=C sort -t $'\t' -k1,1n -k2,2)
}

# Файлы /home/agent — отдельно: в образ машины они попадают с владельцем agent.
# Один tar на дерево, а не cp на файл: tar сохраняет жёсткие ссылки внутри архива.
copy() {
	local base=$1 out=$2 own added other n
	mkdir -p "$out/root" "$out/home"
	own=$(mktemp) added=$(mktemp) other=$(mktemp)
	list >"$own"
	LC_ALL=C comm -13 "$base" "$own" | { grep -v $'^outside\t' || true; } | cut -f1 >"$added"
	# Вне dirs: новое или изменённое (-13) и удалённое (-23).
	LC_ALL=C comm -3 "$base" "$own" | sed 's/^\t//' | { grep $'^outside\t' || true; } | cut -f2 | LC_ALL=C sort -u >"$other"
	if [ -s "$other" ]; then
		n=$(wc -l <"$other")
		echo "box: ВНИМАНИЕ: образ агента изменил $n файлов и папок вне ${dirs[*]} — в машину они НЕ попадут:" >&2
		head -n 20 "$other" | sed 's/^/box:   /' >&2
		[ "$n" -le 20 ] || echo "box:   … и ещё $((n - 20))" >&2
		echo "box: если агенту они нужны, поставьте их в его Dockerfile в эти папки или в box-base." >&2
	fi
	sed -n 's|^/home/agent/||p' "$added" |
		tar -C /home/agent --no-recursion --verbatim-files-from -T - -cf - |
		tar -C "$out/home" -xpf -
	sed '\|^/home/agent/|d; s|^/||' "$added" |
		tar -C / --no-recursion --verbatim-files-from -T - -cf - |
		tar -C "$out/root" -xpf -
	unlink_hard "$out/root"
	echo "box: что агент добавил поверх box-base для машины: $(wc -l <"$added") файлов и папок"
	rm -f "$own" "$added" "$other"
}

case ${1:-} in
list) list ;;
copy) copy "$2" "$3" ;;
*)
	echo "использование: $0 list | copy LIST OUT" >&2
	exit 2
	;;
esac
