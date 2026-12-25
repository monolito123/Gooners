package br.com.gooners.pay.data

import br.com.gooners.pay.core.records.RecordStore
import java.io.File

/** Past sales and statements in a directory of the app's private files (excluded from backups), each written atomically. */
class FileRecordStore(private val dir: File) : RecordStore {
    override fun names(): List<String> = dir.list().orEmpty().toList()

    override fun read(name: String): String? = FileJournalStore(File(dir, name)).read()

    override fun write(name: String, text: String) {
        dir.mkdirs()
        FileJournalStore(File(dir, name)).write(text)
    }

    override fun delete(name: String) = FileJournalStore(File(dir, name)).delete()
}
