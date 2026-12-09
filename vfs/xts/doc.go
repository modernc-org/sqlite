// Copyright 2026 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package xts keeps a database encrypted on its storage: a VFS that goes on
// top of another one, SQLite's own by default, and encrypts what SQLite
// writes through it with AES-256 in XTS mode.
//
//	name, closer, err := xts.Register("", key)
//	if err != nil {
//		return err
//	}
//
//	defer closer.Close()
//
//	db, err := sql.Open("sqlite", "file:app.db?vfs="+name)
//
// The key is 32 bytes that nobody else knows. It is given to [Register] and
// to nothing else: not to a DSN, which ends up in logs and in configuration.
// The package derives no key from a password.
//
// Locking, also between processes, and the code for each platform are those
// of the VFS underneath, with one difference: a database in WAL mode is used
// by one process at a time. An encrypted database is used like any other,
// with the differences this text lists.
//
// # What it protects
//
// Without the key nobody reads the content of the database, of its rollback
// journal, of its write-ahead log or of the temporary files SQLite makes
// while it works on it.
//
// It is the protection a disk encryption gives, and no more:
//
//   - A file that was changed is not detected. Whoever can write the file
//     cannot make a change of his choosing, but he can spoil 16 bytes at a
//     time, and he can put back an older copy of the file or of any part of
//     it. Nothing is authenticated.
//   - The cipher is deterministic. Two copies of a file show which 16-byte
//     blocks changed between them, and two files under one key show which
//     blocks at equal offsets are equal. Use a key for one database only.
//   - The sizes of the files, their names and the times they change are
//     there for anyone to see.
//   - The header of a write-ahead log is stored without the cipher: the page
//     size, the number of checkpoints so far, and two numbers SQLite draws
//     at random. How many frames a log has follows from its size. Which
//     pages they are of does not show.
//   - Two things are stored in plain text, both names of files and no
//     content: a super-journal, the file SQLite keeps for the time of a
//     transaction over several databases, which holds the names of their
//     journals, and the name of that file at the end of each such journal.
//   - The key is in the memory of the process for as long as the VFS is
//     registered.
//
// # Use it for the main database
//
// Open the encrypted database as the main database of a connection, not as
// one attached to a plain one. The temporary files of a connection, where
// sorts and temporary tables too large for memory go, are written through
// the VFS of its main database. With a plain main database they are plain,
// whatever is attached, unless "PRAGMA temp_store=MEMORY" keeps them off the
// storage. SQLite also creates the super-journal through that VFS, and a
// transaction that changes an encrypted database together with another
// database commits only if the package saw that file being created: with an
// encrypted main database, to which plain databases and databases under
// other keys on the same underlying VFS may be attached. Otherwise the
// transaction fails with an I/O error and is rolled back. So does one whose
// super-journal has a name longer than SQLite itself reads back from a
// journal, the longest name of the VFS and a byte, which a path of the main
// database within 12 bytes of that limit gives. Two cases are left as they
// are without the cipher. A database in journal_mode OFF or MEMORY keeps no
// journal on the storage, is asked nothing and commits with the others as
// SQLite has it. And when the main database is in memory or temporary,
// SQLite uses no super-journal and commits the databases one after another.
//
// # The write-ahead log
//
// "PRAGMA journal_mode=WAL" works where the VFS underneath has shared
// memory, as SQLite's own "unix", "unix-excl" and "win32" have. The log is
// encrypted as the database is.
//
// One process at a time has the log of a database open, through one
// registration and under one name of the file. SQLite keeps an index of a
// log in shared memory, which its VFSs keep in a file next to the database
// so that processes can share it, and the index holds checksums of the
// content of pages. The package keeps it in the memory of the process
// instead, for the connections of that process. While one of them has the
// log open, every other process finds the database busy, with the key or
// without it: SQLITE_BUSY, after the time its busy timeout says. So does a
// second registration in the same process, and so does the same file opened
// under a second name that the VFS underneath knows to be the same file, as
// it knows a hard link on Unix. A second name it does not know to be the
// same file, as a hard link on Windows, must not be used, with the cipher
// as without it: nothing keeps the two apart. In the rollback modes
// processes share a database as they do without the cipher.
//
// What follows from it:
//
//   - The first connection of a process reads the whole log to build the
//     index, as SQLite does after a crash.
//   - The file SQLite's VFS keeps its index in, the name of the database
//     with "-shm", is there while the log is open, but not for a database
//     "unix-excl" has opened for writing. The package holds its locks and
//     writes zeros into it and nothing else. The directory has to be
//     writable for it, also for a connection that only reads, and the query
//     parameter readonly_shm=1 is refused.
//   - The file is deleted when the last connection closes, also when the
//     log is kept with SQLITE_FCNTL_PERSIST_WAL, where SQLite leaves it.
//   - A connection that has not used the database yet and leaves WAL mode
//     while another process has the log is told SQLITE_BUSY at once,
//     without the wait of the busy timeout.
//
// On a VFS without shared memory there is no write-ahead log: "unix-none",
// "unix-dotfile", and a VFS made by [modernc.org/sqlite/vfs.Register]. Nor
// is there one for a database opened with the query parameter exclusive=1,
// with which the VFS of Windows lets nobody else open the file, the package
// included. There "PRAGMA journal_mode=WAL" fails with an error, also under
// "PRAGMA locking_mode=EXCLUSIVE", and a database that says in its header
// that it is in WAL mode is not written: such a header comes with a copy
// that SQLite's backup interface makes of a WAL-mode database, and that
// copy fails. If its destination has a journal, the destination is as it
// was; with "PRAGMA journal_mode=OFF" it is damaged, as after any failed
// write in that mode. Copy a WAL-mode database with VACUUM INTO there, or
// switch it to a rollback mode first. A database that is in WAL mode
// already is not opened there: SQLITE_CANTOPEN.
//
// # What it does not do
//
// There is no memory mapping, and the query parameter nolock=1 is refused:
// SQLite would then lock nothing and still act on journals, with no moment
// left at which the key could be checked first.
//
// The files are not those of SQLCipher or of the SQLite Encryption
// Extension, and not those of the vfs/xts package of
// github.com/ncruces/go-sqlite3 either, although the cipher is the same.
//
// # The wrong key, and programs without the key
//
// With another key, and through a VFS that does not encrypt, every statement
// that reads or writes the database fails with SQLITE_NOTADB, and no file is
// changed: the key is checked at the beginning of every transaction, before
// SQLite looks at a journal, and a stored journal begins in a way that keeps
// SQLite from taking it for the journal of a writer that died. Two cases are
// not covered. SQLite deletes a journal it finds next to an empty database
// file, with the cipher as without it. And a program that has had the file
// open, without the cipher, since it was empty can delete a journal by
// changing its journal mode.
//
// A write-ahead log is stored with a header that SQLite reads as one of a
// version it does not know. A program without the key changes neither the
// database nor the log, if the database is not empty and the log is more
// than its header, with the header as it was written. The file with "-shm"
// is SQLite's own, to make, to change and to delete. Such a program fails
// with SQLITE_BUSY while the package has the log open. Afterwards it fails
// with SQLITE_CANTOPEN on every statement, or with
// SQLITE_READONLY_RECOVERY if it may only read the shared memory, and its
// close, which reports no error, leaves the files alone. This holds for a
// SQLite that refuses a log of a version it does not know, as 3.54.1 does,
// and also for a program that had the database open before the log was
// written: what it knew of the log is made invalid when the package opens
// the log. A log of the header alone holds no transaction, and SQLite
// treats it as one of its own that is empty; a log next to an empty
// database file it deletes, with the cipher as without it. The other way
// round, a log that SQLite wrote without the package next to an encrypted
// database is refused through the package with SQLITE_CANTOPEN, and not
// taken for an empty one.
//
// A loss of power while SQLite copies the log into the database can tear
// the first page of the database, which is where the key is checked. The log
// then still has the page, and the key is checked against the log.
//
// # Making and unmaking an encrypted database
//
// "VACUUM INTO 'file:new.db?vfs=NAME'", run on the plain database, writes an
// encrypted copy of it. The other way round the plain VFS has to be named,
// "unix" or "win32": a copy made from a connection that is on the encrypting
// VFS goes through it as well unless the URI says otherwise. The backup
// interface copies into an encrypted database too; from a source in WAL
// mode the copy is in WAL mode, which the VFS underneath has to allow.
//
// # What it costs
//
// AES itself, about 6 microseconds for a page of 4096 bytes on a recent
// processor. Beyond that the VFS tells SQLite less than SQLite's own does:
// that a write may damage the whole sector it touches. SQLite then journals
// by sector and begins a journal with a header of a sector, 4096 bytes,
// where it otherwise writes 512; with the prefix and the length block a
// journal is some 7700 bytes longer than it would be, and more with every
// further header a long transaction puts into it. And every
// write to a journal first reads where the stored journal ends, its size,
// its prefix and its length block, about four small reads for a write, and
// the blocks at its two ends if it does not begin and end on 16 bytes.
// Writes to the database file cost no read. In WAL mode SQLite writes a
// frame as its header and its page, as without the cipher, and for every
// second frame each of the two writes first reads 16 bytes. The first
// connection of a process reads the whole log.
//
// # Format 1
//
// What [Register] writes is fixed: a later format will be asked for in
// another way, and files written now stay readable.
//
// The write-ahead log came after the rest. v1.64.0 of the module, the first
// with the package, has none: it fails a database that is in WAL mode with
// SQLITE_CANTOPEN, as this version does on a VFS without shared memory.
// Switch a database to a rollback mode before a program goes back to that
// version.
//
// The cipher is XTS-AES-256 as in IEEE Std 1619, without ciphertext
// stealing: only whole 16-byte blocks are encrypted. A data unit is 4096
// bytes. The tweak of a data unit is its number as a 64-bit little-endian
// integer in the first 8 bytes of a block, encrypted with the tweak key;
// block j of the unit uses that value times alpha to the power j. The other
// 8 bytes of that block are zero, except in a write-ahead log. A range of a
// file that begins and ends on a block is therefore encrypted on its own,
// whatever is around it.
//
// Each XTS key is 64 bytes of HKDF-SHA256 (RFC 5869) with the key of the
// registration as the input keying material, no salt, and one of these
// strings as the info: the first 32 bytes are the AES-256 key of the data,
// the last 32 that of the tweak.
//
//	modernc.org/sqlite/vfs/xts format 1: database
//	modernc.org/sqlite/vfs/xts format 1: journal
//	modernc.org/sqlite/vfs/xts format 1: journal length
//	modernc.org/sqlite/vfs/xts format 1: key check
//	modernc.org/sqlite/vfs/xts format 1: write-ahead log
//
// A database file: the block at offset x of the content is the block at
// offset x of the stored file, encrypted under the database key with the
// tweak of its place, x/4096 and (x mod 4096)/16. Nothing is added and
// nothing is moved; the file is as long as SQLite made it, which is whole
// pages and so whole blocks.
//
// A temporary file: the same, under 64 random bytes as the XTS key, made for
// that file alone. If SQLite ends it inside a block, the block is completed
// with zeros.
//
// A rollback journal of n bytes is stored as a prefix, the blocks of its
// content, a length block and, in one case, a copy.
//
//   - The prefix is as long as the sector the VFS reports, at least 4096
//     bytes, a power of two. It holds a zero byte, the 14 bytes "sqlite
//     vfs/xts", the byte 1, its own length as a 32-bit little-endian integer,
//     12 zero bytes, and the key check block: 16 bytes, the 15 of "xts key
//     check 1" and a zero byte, encrypted under the key check key as block 0
//     of data unit 0. The rest is zeros.
//   - The block at offset x of the content follows the prefix at offset x,
//     encrypted under the journal key with the tweak of x. If the content
//     does not end on a block, the rest of the last block is not content.
//   - The length block follows the last block of the content. It is the 8
//     bytes "xtsJLEN1" and n as a 64-bit little-endian integer, encrypted
//     under the journal length key with the tweak of the offset in the
//     content at which it lies, n rounded up to 16.
//   - If the content ends with the record SQLite writes for a super-journal,
//     and the package was given that name when SQLite created the
//     super-journal, the record follows the length block in plain text, as
//     SQLite reads it from the end of a file: the name, its length and its
//     checksum as 32-bit big-endian integers, and the 8 bytes d9 d5 05 f9 20
//     a1 63 d7.
//
// A journal without content is a stored file without content: no prefix and
// no length block. The prefix is written with the first content.
//
// What a reader of a stored journal does, which a later version has to go
// on doing for files written now:
//
//   - A prefix is accepted if its length is a power of two from 4096 to
//     65536 and not more than the file, and its key check block is the one
//     of the key. A file without such a prefix holds no journal.
//   - If the file ends with the 8 bytes of a record, and the length field 16
//     bytes before the end says a name of n bytes, and the block n+32 bytes
//     before the end is a valid length block, and the n+16 bytes at the end
//     of the content it tells are the n+16 bytes at the end of the file,
//     then that is the length block and the end of the file is the copy.
//     Otherwise the last block of the file is the length block, if it is a
//     valid one: its length is not zero and, rounded up to 16, is the offset
//     in the content at which the block lies.
//   - Without a valid length block the content is the whole blocks that
//     follow the prefix: the rest of an interrupted write.
//   - A record at the end of the content counts only with its copy. A
//     journal that ends with a record and has no copy of it is read with an
//     end at which SQLite finds no record: behind the length block if there
//     is one, else one or more blocks before the end of the content.
//   - What lies between an earlier end of the content and a later write
//     beyond it is arbitrary; earlier length blocks are among it. SQLite
//     does not read there.
//
// A write-ahead log is stored at the offsets SQLite gives its parts: a
// header of 32 bytes, then frames, each the 24 bytes of its header and a
// page.
//
//   - The header of the log is not encrypted. It is the header SQLite wrote
//     with two changes: the version, bytes 4 to 7, is 0x58545301 instead of
//     3007000, and the checksum, bytes 24 to 31, is computed over the first
//     24 bytes as they are stored, the way SQLite computes it. A reader
//     makes the same exchange the other way round as well: a stored header
//     with 3007000, which is a log SQLite wrote without the package, is
//     read as one with 0x58545301. A header that is not whole, that has
//     another version, or whose checksum is not that of its first 24 bytes
//     is stored and read as it is.
//   - The frames are encrypted under the write-ahead log key, in blocks at
//     multiples of 16 from the beginning of the file. The tweak of a block
//     is the one of its place, with the 8 bytes of the two salts of the
//     header of the log, as they stand there, as the other 8 bytes of the
//     block the tweak key encrypts.
//   - A frame is 8 bytes more than whole blocks. The first frame, and every
//     second one after it, begins on a block. It is stored as it is, and the
//     block its page ends in is completed with 8 zero bytes.
//   - The frames between them begin in the middle of that block and leave
//     it alone. The header of such a frame is stored as one block, the
//     next: the first 8 of its 24 bytes, which are the page number and the
//     size of the database, followed by the last 8, the checksum. The 8
//     bytes between them are the salts of the header of the log and are not
//     stored. The page follows at its own place.
//   - While a transaction is still to compute its checksums again, SQLite
//     writes frame headers whose last 16 bytes are zero, and replaces them
//     before it commits. Of such a header that begins in the middle of a
//     block, the stored block is 8 zero bytes followed by the first 8 bytes
//     of the header. A writer stores a header in the first form if its 8
//     middle bytes are the salts of the log and its page number is not
//     zero, which with a log whose salts are zero includes a header that
//     ends in 16 zero bytes; in the second form if it is not of the first
//     and ends in 16 zero bytes; and no other header. A reader takes a
//     block whose first 4 bytes are not zero for the first form, and any
//     other for the second.
//   - A stored log of 32 bytes or more ends on a block, and one that ends
//     inside a block is read as ending on the block before. A file of fewer
//     than 32 bytes is a part of a header, stored and read as it is.
//
// So no block holds bytes of two frames, and the log is cut at any length of
// 32 bytes or more by cutting the stored file at the next block. Cut below
// 32 bytes, the stored file ends where SQLite says, and what stays of a
// header is put back to the bytes SQLite wrote.
//
// A file SQLite opens as a super-journal is stored as it is.
package xts // import "modernc.org/sqlite/vfs/xts"
