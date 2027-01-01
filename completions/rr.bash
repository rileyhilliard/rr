# bash completion for rr                                   -*- shell-script -*-

__rr_debug()
{
    if [[ -n ${BASH_COMP_DEBUG_FILE:-} ]]; then
        echo "$*" >> "${BASH_COMP_DEBUG_FILE}"
    fi
}

# Homebrew on Macs have version 1.3 of bash-completion which doesn't include
# _init_completion. This is a very minimal version of that function.
__rr_init_completion()
{
    COMPREPLY=()
    _get_comp_words_by_ref "$@" cur prev words cword
}

__rr_index_of_word()
{
    local w word=$1
    shift
    index=0
    for w in "$@"; do
        [[ $w = "$word" ]] && return
        index=$((index+1))
    done
    index=-1
}

__rr_contains_word()
{
    local w word=$1; shift
    for w in "$@"; do
        [[ $w = "$word" ]] && return
    done
    return 1
}

__rr_handle_go_custom_completion()
{
    __rr_debug "${FUNCNAME[0]}: cur is ${cur}, words[*] is ${words[*]}, #words[@] is ${#words[@]}"

    local shellCompDirectiveError=1
    local shellCompDirectiveNoSpace=2
    local shellCompDirectiveNoFileComp=4
    local shellCompDirectiveFilterFileExt=8
    local shellCompDirectiveFilterDirs=16

    local out requestComp lastParam lastChar comp directive args

    # Prepare the command to request completions for the program.
    # Calling ${words[0]} instead of directly rr allows handling aliases
    args=("${words[@]:1}")
    # Disable ActiveHelp which is not supported for bash completion v1
    requestComp="RR_ACTIVE_HELP=0 ${words[0]} __completeNoDesc ${args[*]}"

    lastParam=${words[$((${#words[@]}-1))]}
    lastChar=${lastParam:$((${#lastParam}-1)):1}
    __rr_debug "${FUNCNAME[0]}: lastParam ${lastParam}, lastChar ${lastChar}"

    if [ -z "${cur}" ] && [ "${lastChar}" != "=" ]; then
        # If the last parameter is complete (there is a space following it)
        # We add an extra empty parameter so we can indicate this to the go method.
        __rr_debug "${FUNCNAME[0]}: Adding extra empty parameter"
        requestComp="${requestComp} \"\""
    fi

    __rr_debug "${FUNCNAME[0]}: calling ${requestComp}"
    # Use eval to handle any environment variables and such
    out=$(eval "${requestComp}" 2>/dev/null)

    # Extract the directive integer at the very end of the output following a colon (:)
    directive=${out##*:}
    # Remove the directive
    out=${out%:*}
    if [ "${directive}" = "${out}" ]; then
        # There is not directive specified
        directive=0
    fi
    __rr_debug "${FUNCNAME[0]}: the completion directive is: ${directive}"
    __rr_debug "${FUNCNAME[0]}: the completions are: ${out}"

    if [ $((directive & shellCompDirectiveError)) -ne 0 ]; then
        # Error code.  No completion.
        __rr_debug "${FUNCNAME[0]}: received error from custom completion go code"
        return
    else
        if [ $((directive & shellCompDirectiveNoSpace)) -ne 0 ]; then
            if [[ $(type -t compopt) = "builtin" ]]; then
                __rr_debug "${FUNCNAME[0]}: activating no space"
                compopt -o nospace
            fi
        fi
        if [ $((directive & shellCompDirectiveNoFileComp)) -ne 0 ]; then
            if [[ $(type -t compopt) = "builtin" ]]; then
                __rr_debug "${FUNCNAME[0]}: activating no file completion"
                compopt +o default
            fi
        fi
    fi

    if [ $((directive & shellCompDirectiveFilterFileExt)) -ne 0 ]; then
        # File extension filtering
        local fullFilter filter filteringCmd
        # Do not use quotes around the $out variable or else newline
        # characters will be kept.
        for filter in ${out}; do
            fullFilter+="$filter|"
        done

        filteringCmd="_filedir $fullFilter"
        __rr_debug "File filtering command: $filteringCmd"
        $filteringCmd
    elif [ $((directive & shellCompDirectiveFilterDirs)) -ne 0 ]; then
        # File completion for directories only
        local subdir
        # Use printf to strip any trailing newline
        subdir=$(printf "%s" "${out}")
        if [ -n "$subdir" ]; then
            __rr_debug "Listing directories in $subdir"
            __rr_handle_subdirs_in_dir_flag "$subdir"
        else
            __rr_debug "Listing directories in ."
            _filedir -d
        fi
    else
        while IFS='' read -r comp; do
            COMPREPLY+=("$comp")
        done < <(compgen -W "${out}" -- "$cur")
    fi
}

__rr_handle_reply()
{
    __rr_debug "${FUNCNAME[0]}"
    local comp
    case $cur in
        -*)
            if [[ $(type -t compopt) = "builtin" ]]; then
                compopt -o nospace
            fi
            local allflags
            if [ ${#must_have_one_flag[@]} -ne 0 ]; then
                allflags=("${must_have_one_flag[@]}")
            else
                allflags=("${flags[*]} ${two_word_flags[*]}")
            fi
            while IFS='' read -r comp; do
                COMPREPLY+=("$comp")
            done < <(compgen -W "${allflags[*]}" -- "$cur")
            if [[ $(type -t compopt) = "builtin" ]]; then
                [[ "${COMPREPLY[0]}" == *= ]] || compopt +o nospace
            fi

            # complete after --flag=abc
            if [[ $cur == *=* ]]; then
                if [[ $(type -t compopt) = "builtin" ]]; then
                    compopt +o nospace
                fi

                local index flag
                flag="${cur%=*}"
                __rr_index_of_word "${flag}" "${flags_with_completion[@]}"
                COMPREPLY=()
                if [[ ${index} -ge 0 ]]; then
                    PREFIX=""
                    cur="${cur#*=}"
                    ${flags_completion[${index}]}
                    if [ -n "${ZSH_VERSION:-}" ]; then
                        # zsh completion needs --flag= prefix
                        eval "COMPREPLY=( \"\${COMPREPLY[@]/#/${flag}=}\" )"
                    fi
                fi
            fi

            if [[ -z "${flag_parsing_disabled}" ]]; then
                # If flag parsing is enabled, we have completed the flags and can return.
                # If flag parsing is disabled, we may not know all (or any) of the flags, so we fallthrough
                # to possibly call handle_go_custom_completion.
                return 0;
            fi
            ;;
    esac

    # check if we are handling a flag with special work handling
    local index
    __rr_index_of_word "${prev}" "${flags_with_completion[@]}"
    if [[ ${index} -ge 0 ]]; then
        ${flags_completion[${index}]}
        return
    fi

    # we are parsing a flag and don't have a special handler, no completion
    if [[ ${cur} != "${words[cword]}" ]]; then
        return
    fi

    local completions
    completions=("${commands[@]}")
    if [[ ${#must_have_one_noun[@]} -ne 0 ]]; then
        completions+=("${must_have_one_noun[@]}")
    elif [[ -n "${has_completion_function}" ]]; then
        # if a go completion function is provided, defer to that function
        __rr_handle_go_custom_completion
    fi
    if [[ ${#must_have_one_flag[@]} -ne 0 ]]; then
        completions+=("${must_have_one_flag[@]}")
    fi
    while IFS='' read -r comp; do
        COMPREPLY+=("$comp")
    done < <(compgen -W "${completions[*]}" -- "$cur")

    if [[ ${#COMPREPLY[@]} -eq 0 && ${#noun_aliases[@]} -gt 0 && ${#must_have_one_noun[@]} -ne 0 ]]; then
        while IFS='' read -r comp; do
            COMPREPLY+=("$comp")
        done < <(compgen -W "${noun_aliases[*]}" -- "$cur")
    fi

    if [[ ${#COMPREPLY[@]} -eq 0 ]]; then
        if declare -F __rr_custom_func >/dev/null; then
            # try command name qualified custom func
            __rr_custom_func
        else
            # otherwise fall back to unqualified for compatibility
            declare -F __custom_func >/dev/null && __custom_func
        fi
    fi

    # available in bash-completion >= 2, not always present on macOS
    if declare -F __ltrim_colon_completions >/dev/null; then
        __ltrim_colon_completions "$cur"
    fi

    # If there is only 1 completion and it is a flag with an = it will be completed
    # but we don't want a space after the =
    if [[ "${#COMPREPLY[@]}" -eq "1" ]] && [[ $(type -t compopt) = "builtin" ]] && [[ "${COMPREPLY[0]}" == --*= ]]; then
       compopt -o nospace
    fi
}

# The arguments should be in the form "ext1|ext2|extn"
__rr_handle_filename_extension_flag()
{
    local ext="$1"
    _filedir "@(${ext})"
}

__rr_handle_subdirs_in_dir_flag()
{
    local dir="$1"
    pushd "${dir}" >/dev/null 2>&1 && _filedir -d && popd >/dev/null 2>&1 || return
}

__rr_handle_flag()
{
    __rr_debug "${FUNCNAME[0]}: c is $c words[c] is ${words[c]}"

    # if a command required a flag, and we found it, unset must_have_one_flag()
    local flagname=${words[c]}
    local flagvalue=""
    # if the word contained an =
    if [[ ${words[c]} == *"="* ]]; then
        flagvalue=${flagname#*=} # take in as flagvalue after the =
        flagname=${flagname%=*} # strip everything after the =
        flagname="${flagname}=" # but put the = back
    fi
    __rr_debug "${FUNCNAME[0]}: looking for ${flagname}"
    if __rr_contains_word "${flagname}" "${must_have_one_flag[@]}"; then
        must_have_one_flag=()
    fi

    # if you set a flag which only applies to this command, don't show subcommands
    if __rr_contains_word "${flagname}" "${local_nonpersistent_flags[@]}"; then
      commands=()
    fi

    # keep flag value with flagname as flaghash
    # flaghash variable is an associative array which is only supported in bash > 3.
    if [[ -z "${BASH_VERSION:-}" || "${BASH_VERSINFO[0]:-}" -gt 3 ]]; then
        if [ -n "${flagvalue}" ] ; then
            flaghash[${flagname}]=${flagvalue}
        elif [ -n "${words[ $((c+1)) ]}" ] ; then
            flaghash[${flagname}]=${words[ $((c+1)) ]}
        else
            flaghash[${flagname}]="true" # pad "true" for bool flag
        fi
    fi

    # skip the argument to a two word flag
    if [[ ${words[c]} != *"="* ]] && __rr_contains_word "${words[c]}" "${two_word_flags[@]}"; then
        __rr_debug "${FUNCNAME[0]}: found a flag ${words[c]}, skip the next argument"
        c=$((c+1))
        # if we are looking for a flags value, don't show commands
        if [[ $c -eq $cword ]]; then
            commands=()
        fi
    fi

    c=$((c+1))

}

__rr_handle_noun()
{
    __rr_debug "${FUNCNAME[0]}: c is $c words[c] is ${words[c]}"

    if __rr_contains_word "${words[c]}" "${must_have_one_noun[@]}"; then
        must_have_one_noun=()
    elif __rr_contains_word "${words[c]}" "${noun_aliases[@]}"; then
        must_have_one_noun=()
    fi

    nouns+=("${words[c]}")
    c=$((c+1))
}

__rr_handle_command()
{
    __rr_debug "${FUNCNAME[0]}: c is $c words[c] is ${words[c]}"

    local next_command
    if [[ -n ${last_command} ]]; then
        next_command="_${last_command}_${words[c]//:/__}"
    else
        if [[ $c -eq 0 ]]; then
            next_command="_rr_root_command"
        else
            next_command="_${words[c]//:/__}"
        fi
    fi
    c=$((c+1))
    __rr_debug "${FUNCNAME[0]}: looking for ${next_command}"
    declare -F "$next_command" >/dev/null && $next_command
}

__rr_handle_word()
{
    if [[ $c -ge $cword ]]; then
        __rr_handle_reply
        return
    fi
    __rr_debug "${FUNCNAME[0]}: c is $c words[c] is ${words[c]}"
    if [[ "${words[c]}" == -* ]]; then
        __rr_handle_flag
    elif __rr_contains_word "${words[c]}" "${commands[@]}"; then
        __rr_handle_command
    elif [[ $c -eq 0 ]]; then
        __rr_handle_command
    elif __rr_contains_word "${words[c]}" "${command_aliases[@]}"; then
        # aliashash variable is an associative array which is only supported in bash > 3.
        if [[ -z "${BASH_VERSION:-}" || "${BASH_VERSINFO[0]:-}" -gt 3 ]]; then
            words[c]=${aliashash[${words[c]}]}
            __rr_handle_command
        else
            __rr_handle_noun
        fi
    else
        __rr_handle_noun
    fi
    __rr_handle_word
}

_rr_completion()
{
    last_command="rr_completion"

    command_aliases=()

    commands=()

    flags=()
    two_word_flags=()
    local_nonpersistent_flags=()
    flags_with_completion=()
    flags_completion=()

    flags+=("--help")
    flags+=("-h")
    local_nonpersistent_flags+=("--help")
    local_nonpersistent_flags+=("-h")
    flags+=("--config=")
    two_word_flags+=("--config")
    flags+=("--machine")
    flags+=("-m")
    flags+=("--no-color")
    flags+=("--no-phases")
    flags+=("--no-strict-host-key-checking")
    flags+=("--pretty")
    flags+=("-p")
    flags+=("--quiet")
    flags+=("-q")

    must_have_one_flag=()
    must_have_one_noun=()
    must_have_one_noun+=("bash")
    must_have_one_noun+=("fish")
    must_have_one_noun+=("powershell")
    must_have_one_noun+=("zsh")
    noun_aliases=()
}

_rr_doctor()
{
    last_command="rr_doctor"

    command_aliases=()

    commands=()

    flags=()
    two_word_flags=()
    local_nonpersistent_flags=()
    flags_with_completion=()
    flags_completion=()

    flags+=("--fix")
    local_nonpersistent_flags+=("--fix")
    flags+=("--json")
    local_nonpersistent_flags+=("--json")
    flags+=("--path")
    local_nonpersistent_flags+=("--path")
    flags+=("--requirements")
    local_nonpersistent_flags+=("--requirements")
    flags+=("--config=")
    two_word_flags+=("--config")
    flags+=("--machine")
    flags+=("-m")
    flags+=("--no-color")
    flags+=("--no-phases")
    flags+=("--no-strict-host-key-checking")
    flags+=("--pretty")
    flags+=("-p")
    flags+=("--quiet")
    flags+=("-q")

    must_have_one_flag=()
    must_have_one_noun=()
    noun_aliases=()
}

_rr_exec()
{
    last_command="rr_exec"

    command_aliases=()

    commands=()

    flags=()
    two_word_flags=()
    local_nonpersistent_flags=()
    flags_with_completion=()
    flags_completion=()

    flags+=("--cwd=")
    two_word_flags+=("--cwd")
    local_nonpersistent_flags+=("--cwd")
    local_nonpersistent_flags+=("--cwd=")
    flags+=("--exclude-host=")
    two_word_flags+=("--exclude-host")
    local_nonpersistent_flags+=("--exclude-host")
    local_nonpersistent_flags+=("--exclude-host=")
    flags+=("--exclusive")
    local_nonpersistent_flags+=("--exclusive")
    flags+=("--host=")
    two_word_flags+=("--host")
    local_nonpersistent_flags+=("--host")
    local_nonpersistent_flags+=("--host=")
    flags+=("--local")
    local_nonpersistent_flags+=("--local")
    flags+=("--probe-timeout=")
    two_word_flags+=("--probe-timeout")
    local_nonpersistent_flags+=("--probe-timeout")
    local_nonpersistent_flags+=("--probe-timeout=")
    flags+=("--pull=")
    two_word_flags+=("--pull")
    local_nonpersistent_flags+=("--pull")
    local_nonpersistent_flags+=("--pull=")
    flags+=("--pull-dest=")
    two_word_flags+=("--pull-dest")
    local_nonpersistent_flags+=("--pull-dest")
    local_nonpersistent_flags+=("--pull-dest=")
    flags+=("--skip-requirements")
    local_nonpersistent_flags+=("--skip-requirements")
    flags+=("--tag=")
    two_word_flags+=("--tag")
    local_nonpersistent_flags+=("--tag")
    local_nonpersistent_flags+=("--tag=")
    flags+=("--tail=")
    two_word_flags+=("--tail")
    local_nonpersistent_flags+=("--tail")
    local_nonpersistent_flags+=("--tail=")
    flags+=("--tty")
    local_nonpersistent_flags+=("--tty")
    flags+=("--config=")
    two_word_flags+=("--config")
    flags+=("--machine")
    flags+=("-m")
    flags+=("--no-color")
    flags+=("--no-phases")
    flags+=("--no-strict-host-key-checking")
    flags+=("--pretty")
    flags+=("-p")
    flags+=("--quiet")
    flags+=("-q")

    must_have_one_flag=()
    must_have_one_noun=()
    noun_aliases=()
}

_rr_help()
{
    last_command="rr_help"

    command_aliases=()

    commands=()

    flags=()
    two_word_flags=()
    local_nonpersistent_flags=()
    flags_with_completion=()
    flags_completion=()

    flags+=("--config=")
    two_word_flags+=("--config")
    flags+=("--machine")
    flags+=("-m")
    flags+=("--no-color")
    flags+=("--no-phases")
    flags+=("--no-strict-host-key-checking")
    flags+=("--pretty")
    flags+=("-p")
    flags+=("--quiet")
    flags+=("-q")

    must_have_one_flag=()
    must_have_one_noun=()
    has_completion_function=1
    noun_aliases=()
}

_rr_hook()
{
    last_command="rr_hook"

    command_aliases=()

    commands=()

    flags=()
    two_word_flags=()
    local_nonpersistent_flags=()
    flags_with_completion=()
    flags_completion=()

    flags+=("--config=")
    two_word_flags+=("--config")
    flags+=("--machine")
    flags+=("-m")
    flags+=("--no-color")
    flags+=("--no-phases")
    flags+=("--no-strict-host-key-checking")
    flags+=("--pretty")
    flags+=("-p")
    flags+=("--quiet")
    flags+=("-q")

    must_have_one_flag=()
    must_have_one_noun=()
    noun_aliases=()
}

_rr_host_add()
{
    last_command="rr_host_add"

    command_aliases=()

    commands=()

    flags=()
    two_word_flags=()
    local_nonpersistent_flags=()
    flags_with_completion=()
    flags_completion=()

    flags+=("--dir=")
    two_word_flags+=("--dir")
    local_nonpersistent_flags+=("--dir")
    local_nonpersistent_flags+=("--dir=")
    flags+=("--env=")
    two_word_flags+=("--env")
    local_nonpersistent_flags+=("--env")
    local_nonpersistent_flags+=("--env=")
    flags+=("--local")
    local_nonpersistent_flags+=("--local")
    flags+=("--name=")
    two_word_flags+=("--name")
    local_nonpersistent_flags+=("--name")
    local_nonpersistent_flags+=("--name=")
    flags+=("--skip-probe")
    local_nonpersistent_flags+=("--skip-probe")
    flags+=("--slots=")
    two_word_flags+=("--slots")
    local_nonpersistent_flags+=("--slots")
    local_nonpersistent_flags+=("--slots=")
    flags+=("--ssh=")
    two_word_flags+=("--ssh")
    local_nonpersistent_flags+=("--ssh")
    local_nonpersistent_flags+=("--ssh=")
    flags+=("--tag=")
    two_word_flags+=("--tag")
    local_nonpersistent_flags+=("--tag")
    local_nonpersistent_flags+=("--tag=")
    flags+=("--config=")
    two_word_flags+=("--config")
    flags+=("--machine")
    flags+=("-m")
    flags+=("--no-color")
    flags+=("--no-phases")
    flags+=("--no-strict-host-key-checking")
    flags+=("--pretty")
    flags+=("-p")
    flags+=("--quiet")
    flags+=("-q")

    must_have_one_flag=()
    must_have_one_noun=()
    noun_aliases=()
}

_rr_host_list()
{
    last_command="rr_host_list"

    command_aliases=()

    commands=()

    flags=()
    two_word_flags=()
    local_nonpersistent_flags=()
    flags_with_completion=()
    flags_completion=()

    flags+=("--json")
    local_nonpersistent_flags+=("--json")
    flags+=("--config=")
    two_word_flags+=("--config")
    flags+=("--machine")
    flags+=("-m")
    flags+=("--no-color")
    flags+=("--no-phases")
    flags+=("--no-strict-host-key-checking")
    flags+=("--pretty")
    flags+=("-p")
    flags+=("--quiet")
    flags+=("-q")

    must_have_one_flag=()
    must_have_one_noun=()
    noun_aliases=()
}

_rr_host_remove()
{
    last_command="rr_host_remove"

    command_aliases=()

    commands=()

    flags=()
    two_word_flags=()
    local_nonpersistent_flags=()
    flags_with_completion=()
    flags_completion=()

    flags+=("--config=")
    two_word_flags+=("--config")
    flags+=("--machine")
    flags+=("-m")
    flags+=("--no-color")
    flags+=("--no-phases")
    flags+=("--no-strict-host-key-checking")
    flags+=("--pretty")
    flags+=("-p")
    flags+=("--quiet")
    flags+=("-q")

    must_have_one_flag=()
    must_have_one_noun=()
    noun_aliases=()
}

_rr_host()
{
    last_command="rr_host"

    command_aliases=()

    commands=()
    commands+=("add")
    commands+=("list")
    if [[ -z "${BASH_VERSION:-}" || "${BASH_VERSINFO[0]:-}" -gt 3 ]]; then
        command_aliases+=("ls")
        aliashash["ls"]="list"
    fi
    commands+=("remove")
    if [[ -z "${BASH_VERSION:-}" || "${BASH_VERSINFO[0]:-}" -gt 3 ]]; then
        command_aliases+=("rm")
        aliashash["rm"]="remove"
    fi

    flags=()
    two_word_flags=()
    local_nonpersistent_flags=()
    flags_with_completion=()
    flags_completion=()

    flags+=("--config=")
    two_word_flags+=("--config")
    flags+=("--machine")
    flags+=("-m")
    flags+=("--no-color")
    flags+=("--no-phases")
    flags+=("--no-strict-host-key-checking")
    flags+=("--pretty")
    flags+=("-p")
    flags+=("--quiet")
    flags+=("-q")

    must_have_one_flag=()
    must_have_one_noun=()
    noun_aliases=()
}

_rr_init()
{
    last_command="rr_init"

    command_aliases=()

    commands=()

    flags=()
    two_word_flags=()
    local_nonpersistent_flags=()
    flags_with_completion=()
    flags_completion=()

    flags+=("--force")
    flags+=("-f")
    local_nonpersistent_flags+=("--force")
    local_nonpersistent_flags+=("-f")
    flags+=("--host=")
    two_word_flags+=("--host")
    local_nonpersistent_flags+=("--host")
    local_nonpersistent_flags+=("--host=")
    flags+=("--name=")
    two_word_flags+=("--name")
    local_nonpersistent_flags+=("--name")
    local_nonpersistent_flags+=("--name=")
    flags+=("--non-interactive")
    local_nonpersistent_flags+=("--non-interactive")
    flags+=("--remote-dir=")
    two_word_flags+=("--remote-dir")
    local_nonpersistent_flags+=("--remote-dir")
    local_nonpersistent_flags+=("--remote-dir=")
    flags+=("--skip-probe")
    local_nonpersistent_flags+=("--skip-probe")
    flags+=("--config=")
    two_word_flags+=("--config")
    flags+=("--machine")
    flags+=("-m")
    flags+=("--no-color")
    flags+=("--no-phases")
    flags+=("--no-strict-host-key-checking")
    flags+=("--pretty")
    flags+=("-p")
    flags+=("--quiet")
    flags+=("-q")

    must_have_one_flag=()
    must_have_one_noun=()
    noun_aliases=()
}

_rr_logs_clean()
{
    last_command="rr_logs_clean"

    command_aliases=()

    commands=()

    flags=()
    two_word_flags=()
    local_nonpersistent_flags=()
    flags_with_completion=()
    flags_completion=()

    flags+=("--all")
    local_nonpersistent_flags+=("--all")
    flags+=("--older=")
    two_word_flags+=("--older")
    local_nonpersistent_flags+=("--older")
    local_nonpersistent_flags+=("--older=")
    flags+=("--config=")
    two_word_flags+=("--config")
    flags+=("--machine")
    flags+=("-m")
    flags+=("--no-color")
    flags+=("--no-phases")
    flags+=("--no-strict-host-key-checking")
    flags+=("--pretty")
    flags+=("-p")
    flags+=("--quiet")
    flags+=("-q")

    must_have_one_flag=()
    must_have_one_noun=()
    noun_aliases=()
}

_rr_logs()
{
    last_command="rr_logs"

    command_aliases=()

    commands=()
    commands+=("clean")

    flags=()
    two_word_flags=()
    local_nonpersistent_flags=()
    flags_with_completion=()
    flags_completion=()

    flags+=("--config=")
    two_word_flags+=("--config")
    flags+=("--machine")
    flags+=("-m")
    flags+=("--no-color")
    flags+=("--no-phases")
    flags+=("--no-strict-host-key-checking")
    flags+=("--pretty")
    flags+=("-p")
    flags+=("--quiet")
    flags+=("-q")

    must_have_one_flag=()
    must_have_one_noun=()
    noun_aliases=()
}

_rr_monitor()
{
    last_command="rr_monitor"

    command_aliases=()

    commands=()

    flags=()
    two_word_flags=()
    local_nonpersistent_flags=()
    flags_with_completion=()
    flags_completion=()

    flags+=("--for=")
    two_word_flags+=("--for")
    local_nonpersistent_flags+=("--for")
    local_nonpersistent_flags+=("--for=")
    flags+=("--hosts=")
    two_word_flags+=("--hosts")
    local_nonpersistent_flags+=("--hosts")
    local_nonpersistent_flags+=("--hosts=")
    flags+=("--interval=")
    two_word_flags+=("--interval")
    local_nonpersistent_flags+=("--interval")
    local_nonpersistent_flags+=("--interval=")
    flags+=("--json")
    local_nonpersistent_flags+=("--json")
    flags+=("--once")
    local_nonpersistent_flags+=("--once")
    flags+=("--config=")
    two_word_flags+=("--config")
    flags+=("--machine")
    flags+=("-m")
    flags+=("--no-color")
    flags+=("--no-phases")
    flags+=("--no-strict-host-key-checking")
    flags+=("--pretty")
    flags+=("-p")
    flags+=("--quiet")
    flags+=("-q")

    must_have_one_flag=()
    must_have_one_noun=()
    noun_aliases=()
}

_rr_provision()
{
    last_command="rr_provision"

    command_aliases=()

    commands=()

    flags=()
    two_word_flags=()
    local_nonpersistent_flags=()
    flags_with_completion=()
    flags_completion=()

    flags+=("--check")
    local_nonpersistent_flags+=("--check")
    flags+=("--host=")
    two_word_flags+=("--host")
    local_nonpersistent_flags+=("--host")
    local_nonpersistent_flags+=("--host=")
    flags+=("--yes")
    flags+=("-y")
    local_nonpersistent_flags+=("--yes")
    local_nonpersistent_flags+=("-y")
    flags+=("--config=")
    two_word_flags+=("--config")
    flags+=("--machine")
    flags+=("-m")
    flags+=("--no-color")
    flags+=("--no-phases")
    flags+=("--no-strict-host-key-checking")
    flags+=("--pretty")
    flags+=("-p")
    flags+=("--quiet")
    flags+=("-q")

    must_have_one_flag=()
    must_have_one_noun=()
    noun_aliases=()
}

_rr_prune()
{
    last_command="rr_prune"

    command_aliases=()

    commands=()

    flags=()
    two_word_flags=()
    local_nonpersistent_flags=()
    flags_with_completion=()
    flags_completion=()

    flags+=("--dry-run")
    local_nonpersistent_flags+=("--dry-run")
    flags+=("--host=")
    two_word_flags+=("--host")
    local_nonpersistent_flags+=("--host")
    local_nonpersistent_flags+=("--host=")
    flags+=("--config=")
    two_word_flags+=("--config")
    flags+=("--machine")
    flags+=("-m")
    flags+=("--no-color")
    flags+=("--no-phases")
    flags+=("--no-strict-host-key-checking")
    flags+=("--pretty")
    flags+=("-p")
    flags+=("--quiet")
    flags+=("-q")

    must_have_one_flag=()
    must_have_one_noun=()
    noun_aliases=()
}

_rr_ps()
{
    last_command="rr_ps"

    command_aliases=()

    commands=()

    flags=()
    two_word_flags=()
    local_nonpersistent_flags=()
    flags_with_completion=()
    flags_completion=()

    flags+=("--host=")
    two_word_flags+=("--host")
    local_nonpersistent_flags+=("--host")
    local_nonpersistent_flags+=("--host=")
    flags+=("--config=")
    two_word_flags+=("--config")
    flags+=("--machine")
    flags+=("-m")
    flags+=("--no-color")
    flags+=("--no-phases")
    flags+=("--no-strict-host-key-checking")
    flags+=("--pretty")
    flags+=("-p")
    flags+=("--quiet")
    flags+=("-q")

    must_have_one_flag=()
    must_have_one_noun=()
    noun_aliases=()
}

_rr_pull()
{
    last_command="rr_pull"

    command_aliases=()

    commands=()

    flags=()
    two_word_flags=()
    local_nonpersistent_flags=()
    flags_with_completion=()
    flags_completion=()

    flags+=("--dest=")
    two_word_flags+=("--dest")
    local_nonpersistent_flags+=("--dest")
    local_nonpersistent_flags+=("--dest=")
    flags+=("--dry-run")
    local_nonpersistent_flags+=("--dry-run")
    flags+=("--host=")
    two_word_flags+=("--host")
    local_nonpersistent_flags+=("--host")
    local_nonpersistent_flags+=("--host=")
    flags+=("--probe-timeout=")
    two_word_flags+=("--probe-timeout")
    local_nonpersistent_flags+=("--probe-timeout")
    local_nonpersistent_flags+=("--probe-timeout=")
    flags+=("--tag=")
    two_word_flags+=("--tag")
    local_nonpersistent_flags+=("--tag")
    local_nonpersistent_flags+=("--tag=")
    flags+=("--config=")
    two_word_flags+=("--config")
    flags+=("--machine")
    flags+=("-m")
    flags+=("--no-color")
    flags+=("--no-phases")
    flags+=("--no-strict-host-key-checking")
    flags+=("--pretty")
    flags+=("-p")
    flags+=("--quiet")
    flags+=("-q")

    must_have_one_flag=()
    must_have_one_noun=()
    noun_aliases=()
}

_rr_run()
{
    last_command="rr_run"

    command_aliases=()

    commands=()

    flags=()
    two_word_flags=()
    local_nonpersistent_flags=()
    flags_with_completion=()
    flags_completion=()

    flags+=("--cwd=")
    two_word_flags+=("--cwd")
    local_nonpersistent_flags+=("--cwd")
    local_nonpersistent_flags+=("--cwd=")
    flags+=("--exclude-host=")
    two_word_flags+=("--exclude-host")
    local_nonpersistent_flags+=("--exclude-host")
    local_nonpersistent_flags+=("--exclude-host=")
    flags+=("--exclusive")
    local_nonpersistent_flags+=("--exclusive")
    flags+=("--host=")
    two_word_flags+=("--host")
    local_nonpersistent_flags+=("--host")
    local_nonpersistent_flags+=("--host=")
    flags+=("--local")
    local_nonpersistent_flags+=("--local")
    flags+=("--probe-timeout=")
    two_word_flags+=("--probe-timeout")
    local_nonpersistent_flags+=("--probe-timeout")
    local_nonpersistent_flags+=("--probe-timeout=")
    flags+=("--pull=")
    two_word_flags+=("--pull")
    local_nonpersistent_flags+=("--pull")
    local_nonpersistent_flags+=("--pull=")
    flags+=("--pull-dest=")
    two_word_flags+=("--pull-dest")
    local_nonpersistent_flags+=("--pull-dest")
    local_nonpersistent_flags+=("--pull-dest=")
    flags+=("--repeat=")
    two_word_flags+=("--repeat")
    local_nonpersistent_flags+=("--repeat")
    local_nonpersistent_flags+=("--repeat=")
    flags+=("--skip-requirements")
    local_nonpersistent_flags+=("--skip-requirements")
    flags+=("--tag=")
    two_word_flags+=("--tag")
    local_nonpersistent_flags+=("--tag")
    local_nonpersistent_flags+=("--tag=")
    flags+=("--tail=")
    two_word_flags+=("--tail")
    local_nonpersistent_flags+=("--tail")
    local_nonpersistent_flags+=("--tail=")
    flags+=("--tty")
    local_nonpersistent_flags+=("--tty")
    flags+=("--config=")
    two_word_flags+=("--config")
    flags+=("--machine")
    flags+=("-m")
    flags+=("--no-color")
    flags+=("--no-phases")
    flags+=("--no-strict-host-key-checking")
    flags+=("--pretty")
    flags+=("-p")
    flags+=("--quiet")
    flags+=("-q")

    must_have_one_flag=()
    must_have_one_noun=()
    noun_aliases=()
}

_rr_setup()
{
    last_command="rr_setup"

    command_aliases=()

    commands=()

    flags=()
    two_word_flags=()
    local_nonpersistent_flags=()
    flags_with_completion=()
    flags_completion=()

    flags+=("--config=")
    two_word_flags+=("--config")
    flags+=("--machine")
    flags+=("-m")
    flags+=("--no-color")
    flags+=("--no-phases")
    flags+=("--no-strict-host-key-checking")
    flags+=("--pretty")
    flags+=("-p")
    flags+=("--quiet")
    flags+=("-q")

    must_have_one_flag=()
    must_have_one_noun=()
    noun_aliases=()
}

_rr_status()
{
    last_command="rr_status"

    command_aliases=()

    commands=()

    flags=()
    two_word_flags=()
    local_nonpersistent_flags=()
    flags_with_completion=()
    flags_completion=()

    flags+=("--json")
    local_nonpersistent_flags+=("--json")
    flags+=("--config=")
    two_word_flags+=("--config")
    flags+=("--machine")
    flags+=("-m")
    flags+=("--no-color")
    flags+=("--no-phases")
    flags+=("--no-strict-host-key-checking")
    flags+=("--pretty")
    flags+=("-p")
    flags+=("--quiet")
    flags+=("-q")

    must_have_one_flag=()
    must_have_one_noun=()
    noun_aliases=()
}

_rr_sync()
{
    last_command="rr_sync"

    command_aliases=()

    commands=()

    flags=()
    two_word_flags=()
    local_nonpersistent_flags=()
    flags_with_completion=()
    flags_completion=()

    flags+=("--dry-run")
    local_nonpersistent_flags+=("--dry-run")
    flags+=("--host=")
    two_word_flags+=("--host")
    local_nonpersistent_flags+=("--host")
    local_nonpersistent_flags+=("--host=")
    flags+=("--probe-timeout=")
    two_word_flags+=("--probe-timeout")
    local_nonpersistent_flags+=("--probe-timeout")
    local_nonpersistent_flags+=("--probe-timeout=")
    flags+=("--tag=")
    two_word_flags+=("--tag")
    local_nonpersistent_flags+=("--tag")
    local_nonpersistent_flags+=("--tag=")
    flags+=("--config=")
    two_word_flags+=("--config")
    flags+=("--machine")
    flags+=("-m")
    flags+=("--no-color")
    flags+=("--no-phases")
    flags+=("--no-strict-host-key-checking")
    flags+=("--pretty")
    flags+=("-p")
    flags+=("--quiet")
    flags+=("-q")

    must_have_one_flag=()
    must_have_one_noun=()
    noun_aliases=()
}

_rr_tasks()
{
    last_command="rr_tasks"

    command_aliases=()

    commands=()

    flags=()
    two_word_flags=()
    local_nonpersistent_flags=()
    flags_with_completion=()
    flags_completion=()

    flags+=("--json")
    local_nonpersistent_flags+=("--json")
    flags+=("--config=")
    two_word_flags+=("--config")
    flags+=("--machine")
    flags+=("-m")
    flags+=("--no-color")
    flags+=("--no-phases")
    flags+=("--no-strict-host-key-checking")
    flags+=("--pretty")
    flags+=("-p")
    flags+=("--quiet")
    flags+=("-q")

    must_have_one_flag=()
    must_have_one_noun=()
    noun_aliases=()
}

_rr_unlock()
{
    last_command="rr_unlock"

    command_aliases=()

    commands=()

    flags=()
    two_word_flags=()
    local_nonpersistent_flags=()
    flags_with_completion=()
    flags_completion=()

    flags+=("--all")
    flags+=("-a")
    local_nonpersistent_flags+=("--all")
    local_nonpersistent_flags+=("-a")
    flags+=("--slot=")
    two_word_flags+=("--slot")
    local_nonpersistent_flags+=("--slot")
    local_nonpersistent_flags+=("--slot=")
    flags+=("--config=")
    two_word_flags+=("--config")
    flags+=("--machine")
    flags+=("-m")
    flags+=("--no-color")
    flags+=("--no-phases")
    flags+=("--no-strict-host-key-checking")
    flags+=("--pretty")
    flags+=("-p")
    flags+=("--quiet")
    flags+=("-q")

    must_have_one_flag=()
    must_have_one_noun=()
    noun_aliases=()
}

_rr_update()
{
    last_command="rr_update"

    command_aliases=()

    commands=()

    flags=()
    two_word_flags=()
    local_nonpersistent_flags=()
    flags_with_completion=()
    flags_completion=()

    flags+=("--check")
    local_nonpersistent_flags+=("--check")
    flags+=("--force")
    local_nonpersistent_flags+=("--force")
    flags+=("--config=")
    two_word_flags+=("--config")
    flags+=("--machine")
    flags+=("-m")
    flags+=("--no-color")
    flags+=("--no-phases")
    flags+=("--no-strict-host-key-checking")
    flags+=("--pretty")
    flags+=("-p")
    flags+=("--quiet")
    flags+=("-q")

    must_have_one_flag=()
    must_have_one_noun=()
    noun_aliases=()
}

_rr_version()
{
    last_command="rr_version"

    command_aliases=()

    commands=()

    flags=()
    two_word_flags=()
    local_nonpersistent_flags=()
    flags_with_completion=()
    flags_completion=()

    flags+=("--short")
    local_nonpersistent_flags+=("--short")
    flags+=("--config=")
    two_word_flags+=("--config")
    flags+=("--machine")
    flags+=("-m")
    flags+=("--no-color")
    flags+=("--no-phases")
    flags+=("--no-strict-host-key-checking")
    flags+=("--pretty")
    flags+=("-p")
    flags+=("--quiet")
    flags+=("-q")

    must_have_one_flag=()
    must_have_one_noun=()
    noun_aliases=()
}

_rr_root_command()
{
    last_command="rr"

    command_aliases=()

    commands=()
    commands+=("completion")
    commands+=("doctor")
    commands+=("exec")
    commands+=("help")
    commands+=("hook")
    commands+=("host")
    commands+=("init")
    commands+=("logs")
    commands+=("monitor")
    commands+=("provision")
    commands+=("prune")
    commands+=("ps")
    if [[ -z "${BASH_VERSION:-}" || "${BASH_VERSINFO[0]:-}" -gt 3 ]]; then
        command_aliases+=("locks")
        aliashash["locks"]="ps"
    fi
    commands+=("pull")
    commands+=("run")
    commands+=("setup")
    commands+=("status")
    commands+=("sync")
    commands+=("tasks")
    commands+=("unlock")
    commands+=("update")
    commands+=("version")

    flags=()
    two_word_flags=()
    local_nonpersistent_flags=()
    flags_with_completion=()
    flags_completion=()

    flags+=("--config=")
    two_word_flags+=("--config")
    flags+=("--machine")
    flags+=("-m")
    flags+=("--no-color")
    flags+=("--no-phases")
    flags+=("--no-strict-host-key-checking")
    flags+=("--pretty")
    flags+=("-p")
    flags+=("--quiet")
    flags+=("-q")

    must_have_one_flag=()
    must_have_one_noun=()
    noun_aliases=()
}

__start_rr()
{
    local cur prev words cword split
    declare -A flaghash 2>/dev/null || :
    declare -A aliashash 2>/dev/null || :
    if declare -F _init_completion >/dev/null 2>&1; then
        _init_completion -s || return
    else
        __rr_init_completion -n "=" || return
    fi

    local c=0
    local flag_parsing_disabled=
    local flags=()
    local two_word_flags=()
    local local_nonpersistent_flags=()
    local flags_with_completion=()
    local flags_completion=()
    local commands=("rr")
    local command_aliases=()
    local must_have_one_flag=()
    local must_have_one_noun=()
    local has_completion_function=""
    local last_command=""
    local nouns=()
    local noun_aliases=()

    __rr_handle_word
}

if [[ $(type -t compopt) = "builtin" ]]; then
    complete -o default -F __start_rr rr
else
    complete -o default -o nospace -F __start_rr rr
fi

# ex: ts=4 sw=4 et filetype=sh
